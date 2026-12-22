# Cursor agent backend: the wire protocol

Everything here was verified live against Cursor 3.16.29 on 2026-08-20. Inference, tool calls,
sign-in and refresh were verified again as 3.35.11 on 2026-12-22. It is what a
pure-Go client needs; no CLI, no bundled runtime, no subprocess.

## Endpoint

```
POST https://agentn.api5.cursor.sh/agent.v1.AgentService/<Method>
```

`agentn.global.api5.cursor.sh` answers identically. **HTTP/2 is mandatory** — forcing
HTTP/1.1 returns a bare `464` with no body.

This is *not* `api2.cursor.sh`. The older `aiserver.v1` chat RPCs still resolve there but
are dead ends:

| Path | Result |
| --- | --- |
| `aiserver.v1.AiService/StreamChat` | `ERROR_DEPRECATED`, at any client version |
| `aiserver.v1.ChatService/StreamUnifiedChatWithTools` | `ERROR_GPT_4_VISION_PREVIEW_RATE_LIMIT` / "Update Required", regardless of header fidelity |

Every public reverse-engineering project targets those two. That is why they no longer work.
`api2.cursor.sh` is still correct for account and catalog reads (`DashboardService/GetMe`,
`AiService/AvailableModels`, `DashboardService/GetCurrentPeriodUsage`).

## Methods on `agent.v1.AgentService`

| Method | Kind | Notes |
| --- | --- | --- |
| `Run` | BiDiStreaming | The real inference path. |
| `RunSSE` | ServerStreaming | Read side of a bidi-over-SSE shim; takes only a `BidiRequestId`. Browsers need it, Go does not. |
| `RunPoll` | ServerStreaming | Polling variant. |
| `GetUsableModels` | Unary | 204 models. Its output maps 1:1 onto `agent.v1.ModelDetails`. |
| `GetDefaultModelForCli` | Unary | |
| `GetAllowedModelIntents` | Unary | Internal-only: "Invalid internal service header". |

Go can drive `Run` directly, because `net/http` over HTTP/2 does full-duplex. That is the
one place a Go client has it *easier* than Cursor's own TypeScript client.

## Authentication

`authorization: bearer <accessToken>`, where the token is read from Cursor's SQLite state DB:

```
~/Library/Application Support/Cursor/User/globalStorage/state.vscdb
  SELECT value FROM ItemTable WHERE key='cursorAuth/accessToken';   -- JWT, ~412 chars
  SELECT value FROM ItemTable WHERE key='cursorAuth/refreshToken';  -- for renewal
```

It is a WorkOS session JWT (`iss=https://authentication.cursor.sh`, `aud=https://cursor.com`,
`type=session`), valid ~60 days.

## Headers

Beyond `authorization`, the client sends the set below. The agent backend also
gates on the version: from 2026-12-14 it refused 3.16.29 with "Update Required".

```
content-type: application/connect+json     (or application/connect+proto)
connect-protocol-version: 1
x-cursor-checksum: <see below>
x-cursor-client-version: 3.35.11
x-cursor-client-type: ide                  # "glass" when the Glass layout is active
x-cursor-client-os: darwin
x-cursor-client-arch: arm64
x-cursor-client-device-type: desktop
x-cursor-timezone: <IANA zone>
x-ghost-mode: false
x-session-id: <uuid>
```

Do **not** send `x-cursor-client-commit`: the real client only sets it for Anysphere
internal users. `x-client-key` and `x-cursor-config-version` are not set on this path either.

### The checksum

Two details that every published port gets wrong:

```js
const C = Math.floor(Date.now()/1e6),                       // ms / 1e6, not epoch ms
      T = new Uint8Array([C>>40&255, C>>32&255, C>>24&255,  // JS shifts are MOD 32:
                          C>>16&255, C>>8&255, C&255]);     // C>>40 === C>>8, C>>32 === C>>0
```

then a rolling XOR (`w=165; b[i] = (b[i]^w) + i%256; w = b[i]`), then **unpadded base64url**
(`base64Fn: n => fx(Ri.wrap(n), !1, !0)`), concatenated as
`<enc><machineId>/<macMachineId>`. Both ids come from `storage.json`
(`telemetry.machineId`, `telemetry.macMachineId`, 64 hex chars each).

A big-integer port yields zero bytes where the real client has data, and standard padded
base64 changes the encoding. Get both right.

## Framing

Connect streaming framing, in both directions: `[flags:1][len:4 big-endian][payload]`.
`flags & 0x02` marks the end-of-stream frame, whose JSON carries `{"error":{...}}` on failure.

## The Run request

`agent.v1.AgentClientMessage`, oneof on field 1 = `run_request`:

```jsonc
{"runRequest": {
  "conversationState": {},          // REQUIRED. Empty object is fine for a fresh turn.
  "action": {"userMessageAction": {
    "userMessage": {"text": "...", "messageId": "<uuid>"},
    "requestContext": {}
  }},
  "modelDetails": {                 // copy a row from GetUsableModels verbatim
    "modelId": "composer-2.5", "displayModelId": "composer-2.5",
    "displayName": "Composer 2.5", "displayNameShort": "Composer 2.5", "maxMode": false
  },
  "conversationId": "<uuid>"
}}
```

Omitting `conversationState` fails with `invalid_argument: Conversation state is required`.
Its real type is `agent.v1.ConversationStateStructure` (a minified var collision makes a
naive bundle scrape report `UpdateEnvironmentVariablesResponse`; that is wrong).

## The response stream

Frames are `agent.v1.AgentServerMessage`. Observed on a minimal turn:

| Envelope | Meaning |
| --- | --- |
| `interactionUpdate.heartbeat` | Keepalive. Ignore. |
| `interactionUpdate.thinkingDelta` | Reasoning text, streamed. |
| `interactionUpdate.textDelta` | **Assistant text, streamed.** |
| `interactionUpdate.tokenDelta` | Incremental token count. |
| `interactionUpdate.thinkingCompleted` / `stepCompleted` | Phase markers. |
| `interactionUpdate.turnEnded` | **Final token accounting.** |
| `kvServerMessage.setBlobArgs` | Server pushing conversation blobs for the client to store. |

`turnEnded` is the usage record:

```json
{"turnEnded": {"inputTokens": "11835", "outputTokens": "247",
               "cacheReadTokens": "11808", "cacheWriteTokens": "0", "reasoningTokens": "0"}}
```

Counts are **strings**, not numbers. Parse accordingly.

## Tools

`Run` is bidirectional because the *server* asks the *client* to execute tools. The run request's
`mcpTools.mcpTools[]` accepts a client tool name, description, and JSON input schema. Cursor then
emits both:

- `interactionUpdate.toolCallStarted`, for UI state;
- `execServerMessage.mcpArgs`, carrying the exact tool name, call id, and decoded arguments.

The client replies on the request side of the same HTTP/2 stream with
`execClientMessage.mcpResult`, then `execClientControlMessage.streamClose` for that exec id. It also
sends `clientHeartbeat` every five seconds, matching Cursor's client. The server resumes inference
and eventually emits `turnEnded` with accounting for the entire loop.

Before calling a tool, the backend can send `execServerMessage.mcpStateExecArgs` to refresh its
catalog. Reply with `execClientMessage.mcpStateExecResult.success.servers`, using the request's
execution id. Each server supplies `serverName`, `serverIdentifier` and the current tool definitions.
Close that execution with `execClientControlMessage.streamClose`, then continue reading the original
turn. This exchange also occurs during tool-result continuations. Ignoring it leaves the backend
waiting for a response while it sends only heartbeats. This handshake was verified live on 2026-10-28.

The backend can also choose built-in workspace tools such as `readArgs` or `shellStreamArgs` even when caller tools
are advertised as MCP tools. The gateway replies with a typed native error and closes that
execution, allowing the agent to choose an advertised MCP tool on the same live turn. It never
reads caller paths or executes commands on the server. Unknown native operations fail explicitly;
repeated unavailable requests are bounded instead of waiting for the idle timeout. This path was
reproduced live on 2026-11-23 with Cursor 3.22.12 schemas.

Cursor's own agent client aborts a stream after 30 seconds without meaningful activity. The bridge
uses the same guard: text, thinking, tool, error, and terminal frames reset it; server heartbeat-only
traffic does not. This bounds a stuck run without shortening the overall timeout of a long but active
turn.

The OpenAI bridge uses this to keep execution on the downstream coding client: it returns a normal
`tool_calls` assistant message, holds the Cursor stream open, consumes the following `role: tool`
message, and writes that result back as `mcpResult`. Nothing is executed on the gateway host.

A `role: tool` message can arrive without a matching live Cursor stream when another CPA provider
created the tool call before fallback, or when the plugin restarted during execution. In that case
the bridge renders the assistant call, JSON arguments, and tool result into a fresh labelled prompt
and explicitly tells Cursor to continue from the completed result rather than repeat the call. This
loses the private intermediate state but avoids rejecting an otherwise valid cross-provider turn.

## The account plane

A second host, `https://api2.cursor.sh`, serves everything that is not inference. The chat RPCs
that used to live there (`aiserver.v1.AiService/StreamChat` and friends) are retired and refuse
every request, but the account plane is current and is what Cursor's own dashboard reads.

| Call | Shape | What it gives |
| --- | --- | --- |
| `aiserver.v1.DashboardService/GetMe` | Connect unary, `{}` | `authId`, `email`, `userId` |
| `aiserver.v1.DashboardService/GetAggregatedUsageEvents` | Connect unary, `{}` | per-model tokens and spend for the billing period, plus totals |
| `aiserver.v1.DashboardService/GetHardLimit` | Connect unary, `{}` | usage-based spend policy |
| `GET /auth/full_stripe_profile` | plain REST | plan, subscription status, billing period |

`GetAggregatedUsageEvents` is the one that matters. Its token counts are **strings** on the wire,
as in `turnEnded`, and its `totalCents` is a float carrying real fractional cents:

```json
{"aggregations":[{"modelIntent":"composer-2.5","inputTokens":"63830","outputTokens":"1114",
  "cacheReadTokens":"78210","totalCents":5.0342,"tier":2}],
 "totalInputTokens":"1996765","totalCostCents":1197.80285}
```

Do not use `GET /auth/usage`. It still answers 200, and it reports a single legacy `gpt-4` bucket
that has read zero for a long time, so a quota view built on it looks healthy and says nothing.

## Signing in

Cursor's desktop client uses a PKCE-shaped device flow. Reproducing it is what lets a third party
obtain a credential without a person copying one out of `state.vscdb`.

1. Generate 32 random bytes and encode them **unpadded base64url**. That string is the verifier.
2. The challenge is `base64url(sha256(verifier))`, where the hash is taken over the **encoded
   verifier string**, not over the random bytes behind it. This is the detail that silently breaks
   a port: the login page accepts a challenge derived from the raw bytes, and the poll then never
   matches it.
3. Open `https://cursor.com/loginDeepControl?challenge=<challenge>&uuid=<uuid>&mode=login&supportsSelectedTeamLogin=true`.
4. Poll `GET https://api2.cursor.sh/auth/poll?uuid=<uuid>&verifier=<verifier>`:
   - `404` means nobody has finished the browser side yet. It is the normal pending answer, not an error.
   - `403` means an account sign-in policy refused the login.
   - `200` returns `{"accessToken":…,"refreshToken":…,"authId":…}`.

The access token is a WorkOS session JWT (`iss=https://authentication.cursor.sh`,
`aud=https://cursor.com`), valid roughly 60 days.

### Refreshing

```
POST https://api2.cursor.sh/oauth/token
content-type: application/json

{"grant_type":"refresh_token","refresh_token":"…"}
```

The reply is `{"access_token":…}` in snake_case, unlike the camelCase poll reply. When it carries no
`refresh_token`, the new access token is also the next refresh token; the old one expires with its
session. A reply carrying `shouldLogout: true` means the session was ended upstream and the
credential is dead.

### Device identity

`machineId` and `macMachineId` are 32 random bytes as lowercase hex. They feed the request
checksum and are not derived from any real hardware property, so a server-side install can mint
its own at login and then hold them stable.

## Thinking

Reasoning arrives as `thinkingDelta` (`text`, `thinking_style`) updates, closed by
`thinkingCompleted`, and `turnEnded` reports a matching `reasoningTokens`.

**Reasoning is emitted per request, not per model.** Nothing has to be enabled: `ModelDetails` has
a `thinking_details` field whose message `agent.v1.ThinkingDetails` is empty, and Cursor's own
client never sets it anywhere in its bundle. The model decides, and it decides on difficulty. A
`-thinking-` model id answering an easy question returns no `thinkingDelta` at all and
`reasoningTokens: "0"`.

That is a trap for anyone testing this path. Measured on the same build:

| model | prompt | thinkingDelta | reasoningTokens |
| --- | --- | --- | --- |
| `claude-opus-5-thinking-low` | "17 sheep, all but 9 run away" | 0 | 0 |
| `claude-opus-5-thinking-xhigh` | smallest n where n! has 100 trailing zeros | 3 | (turn stalled) |
| `gpt-5.6-sol-high` | same | 87 | 98 |

A test that concludes "this backend does not send reasoning" has probably just asked something
easy.

## Turns that never end

The Run stream is bidirectional because the server can ask the *client* to execute a tool. It
announces this with `toolCallStarted` and then waits.

A client that does not answer never receives `turnEnded`. The stream goes quiet or closes, and
whatever text arrived is a partial answer that stops mid-sentence, with no usage counts. Observed
live: `claude-opus-5-thinking-xhigh` emitted `toolCallStarted`, produced "I will verify with a
quick computation after working out the reasoning.", and never closed the turn.

Treat a stream that ends without `turnEnded` as a failed turn, not a short one. There is no way to
tell the difference from the text alone.

## Recovering the schema

Cursor bundles protobuf-es v1, which keeps every message as a plain JS literal in
`Cursor.app/Contents/Resources/app/out/vs/workbench/workbench.desktop.main.js`:

```js
Xyz = A.makeMessageType("agent.v1.Foo", () => [{no:1,name:"bar",kind:"scalar",T:9}])
```

so the whole schema (6252 messages, 520 enums, 1097 of them `agent.v1.*`) is recoverable by
text alone. Beware minified variable reuse: resolve a `T:` reference by finding the
assignment, and check whether that variable is assigned more than once.
