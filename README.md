# cliproxy-cursor-provider

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that exposes the models on a
Cursor subscription to any OpenAI-compatible client, alongside your other providers.

CLIProxyAPI has no built-in Cursor provider ([issue #1399](https://github.com/router-for-me/CLIProxyAPI/issues/1399)),
and Cursor publishes no OpenAI-compatible endpoint of its own. This plugin closes that gap by
speaking Cursor's agent backend directly.

**It is pure Go.** No CLI, no bundled runtime, no subprocess: serving a request is an HTTP/2 call
from the plugin's own process. The wire contract is written up in [docs/protocol.md](docs/protocol.md).

## Requirements

- CLIProxyAPI built with plugin support. Verify with:
  ```bash
  curl -sD - -o /dev/null http://127.0.0.1:8317/v0/management/plugins | grep -i x-cpa-support-plugin
  # X-Cpa-Support-Plugin: 1
  ```
- A Cursor plan. Usage is drawn from your plan's included pools, not billed as a separate API.

## Install

Download the artifact for your platform from
[Releases](https://github.com/davidfarah2003/cliproxy-cursor-provider/releases) and place it in the
plugin directory. The plugin ID is the filename without its extension, so keep the name.

```
plugins/cursor.so       # Linux
plugins/cursor.dylib    # macOS
plugins/cursor.dll      # Windows
```

Enable it in `config.yaml`:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cursor:
      enabled: true
      priority: 1
```

Restart the proxy, open the management panel, and sign in to Cursor from the plugin's entry.
The browser flow is Cursor's own; when it completes, the account's models are registered and
you can use them immediately. Nothing has to be copied out of a Cursor install.

The account then shows up under **Auth Files** like any first-party provider, with health,
routing priority, and per-credential enable/disable:

![Auth Files with a Cursor credential](docs/images/auth-files-routing.png)

## Signing in without a browser

For a headless install that cannot run the login, supply a session token instead. Create a
marker auth file naming the provider, and put the credential in config:

```bash
echo '{"type":"cursor"}' > auths/cursor.json     # path from auth-dir in config.yaml
```

```yaml
    cursor:
      enabled: true
      priority: 1
      access_token: "eyJ..."     # cursorAuth/accessToken from Cursor's state.vscdb
```

A configured token cannot be refreshed, so it expires after about 60 days. A token obtained by
signing in carries a refresh token and is renewed automatically.

## Quota

The panel gains a **Cursor Quota** page, one card per signed-in account: the account's email, plan
and subscription state, its usage-based spend policy, and a per-model table of input, output and
cache tokens with the actual cost of each, costliest first. Below that, what this gateway itself
has sent since the plugin last loaded.

![Cursor Quota page](docs/images/cursor-quota.png)

The figures come from `aiserver.v1.DashboardService/GetAggregatedUsageEvents`, the same call
Cursor's own dashboard makes. The older `GET /auth/usage` endpoint is deliberately not used: it
still answers, and it reports a single legacy `gpt-4` bucket that has read zero for a long time,
so a quota page built on it looks healthy and tells you nothing.

## Sharing a model id with another provider

CLIProxyAPI pools every credential that can serve a model id and moves to the next one when a
credential is spent or rate limited. The plugin folds Cursor's effort-specific ids onto their
canonical family automatically: `claude-opus-5-thinking-high` joins `opus-5`,
`gemini-3.7-flash-medium` joins `gemini-3.7-flash`, and `cursor-grok-4.6-xhigh` joins `grok-4.6`.

A request for `opus-5` can therefore be served by a Claude credential or by Cursor. The
request's `reasoning_effort` selects Cursor's concrete variant. Cursor auth records default to CPA
priority `-100`, so normal first-party subscriptions are selected first and Cursor is used only when
the higher priority tier is unavailable or cooling. The gateway can then fall back without a
client-visible model change.

`model_aliases` remains available for exceptional renames that cannot be derived from the catalog:

```yaml
    cursor:
      model_aliases: "legacy-opus=claude-opus-5-thinking-high"
```

An alias is advertised only when the account actually has the target model, and replies retain the
client-visible id.

## Configuration

| Field | Default | Meaning |
| --- | --- | --- |
| `access_token` | *(none)* | Cursor session token. Without it the plugin registers no models. |
| `machine_id` | *(empty)* | `telemetry.machineId`; feeds the request checksum. |
| `mac_machine_id` | *(empty)* | `telemetry.macMachineId`. |
| `timeout_seconds` | `600` | Per-request timeout. |
| `credential_priority` | `-100` | CPA priority tier; keeps Cursor behind first-party subscriptions while preserving fallback. |
| `model_aliases` | *(none)* | Exceptional `alias=cursor-model` pairs; normal effort aliases are automatic. |

The host delivers this block to the plugin as YAML, not as JSON. A plugin that reads it as a
JSON object silently runs with no credential: it registers no models and refuses every request.
`TestApplyConfigReadsHostYAML` pins the envelope a running host actually sends.

## Models

Each signed-in account contributes its own availability catalog, fetched from the backend's own
`GetUsableModels` (204 raw variants on a current Ultra plan). If a credential is absent or the
backend refuses, **that account registers no models at all** rather than advertising names the
gateway would then fail to serve.

The Cursor model list is cached on one client per exact credential/device configuration, so normal
requests do not pay another `GetUsableModels` round trip before inference. Reconfiguring the plugin
or changing the token, device identity, or timeout replaces that client.

Capabilities are resolved separately from the original model owner's catalog through
[models.dev](https://models.dev): OpenAI for GPT, Anthropic for Claude, Google for Gemini, xAI for
Grok, and the corresponding owners for GLM, DeepSeek, and Kimi. Successful metadata is cached for
24 hours and retained across a temporary catalog outage. Matching is owner-scoped and exact; a new
or ambiguous model remains available with its limits unspecified rather than inheriting a generic
context window.

Cursor enumerates each reasoning effort and speed combination as its own model id. The plugin does
not publish those combinations separately. It publishes one canonical family id with the supported
reasoning levels and maps each request onto the matching Cursor variant. For example, the Cursor
entries `gemini-3.7-flash-low`, `-medium`, and `-high` appear to clients as one
`gemini-3.7-flash` model.

## Automatic discovery

No client-side model list has to be maintained. Adding a model to Cursor makes its canonical family
eligible on the next catalog refresh. Once the original model owner's catalog exposes an exact
metadata record, context/output limits, modalities, and reasoning capabilities appear automatically.
Until then the plugin publishes no invented limits. This is deliberate: an unknown limit is safer
than a plausible but wrong `272K` fallback.

## Token accounting

Token counts are the backend's own, read from the `turnEnded` frame that closes each turn. They
are not estimated. Alongside `prompt_tokens` / `completion_tokens` / `total_tokens`, cached tokens
are reported as `prompt_tokens_details.cached_tokens` and reasoning as
`completion_tokens_details.reasoning_tokens`, so nothing the backend counts is dropped on the way
out.

## Reasoning

When the backend streams reasoning, it is forwarded as `reasoning_content` on the message and as a
`reasoning_content` delta in the stream, ahead of the answer it explains.

Clients select reasoning with the standard `reasoning_effort` request field on the canonical model
id. Cursor expresses the same choice as a model-id suffix, so the plugin translates the field before
calling its backend. A model may still produce no visible reasoning for an easy question; the
backend decides how much work the selected tier actually needs. Measured on the same build,
`gpt-5.6-sol` at high effort produced 87 thinking deltas and 98 reasoning tokens on a hard arithmetic
problem, and zero on a riddle. If you are testing this path, ask something hard.

## How requests are served, and why that matters for accounting

The gateway records usage only for requests its own executors serve. A plugin executor is not one
of them: the plugin host never publishes a usage record, so a provider served over the executor ABI
is missing from `/v0/management/usage-queue` and from everything downstream of it, including
per-key attribution and any dashboard reading that queue.

So this plugin does not register an executor. It serves inference over a loopback
OpenAI-compatible endpoint of its own, bound to `127.0.0.1` on an ephemeral port and guarded by a
key minted at startup, and it puts that endpoint in the auth record's `base_url`. The gateway then
routes the provider through its own OpenAI-compatible executor, which reads the `usage` block off
each response and records it like any other provider's traffic. The account half of the key names
which signed-in account a request belongs to, so several Cursor accounts stay separately routed.

Two things follow. Requests are counted: they appear in the usage queue with real input, output,
cached and reasoning token counts, and in this plugin's own quota page. And the models work from
any client protocol the gateway speaks, not only chat-completions, because the translation happens
upstream of this plugin: `/v1/messages` and the rest reach Cursor models unchanged.

The auth record also forwards the client's stable session-affinity header to the loopback. The
plugin maps it deterministically onto Cursor's `conversationId`, `agentSessionId`, and
`x-session-id`, so turns in one downstream session stay in one Cursor cache namespace instead of
minting a fresh identity for every request.

## Tool calling

OpenAI function tools are published to Cursor as MCP definitions. When Cursor asks for one, the
plugin returns a normal OpenAI `tool_calls` completion and keeps Cursor's bidirectional stream open.
Pending executions are isolated by credential, downstream session, and tool-call id, so parallel
sessions and multiple outstanding calls cannot consume one another's results. Each live run sends
the same five-second client heartbeat as Cursor and aborts after 30 seconds without meaningful
activity; server heartbeat-only traffic does not keep a stuck turn alive. CPA classifies that exact
stall as request-scoped, so it can retry or fall back without cooling the whole Cursor credential.
The client executes the tool, sends the following `role: tool` message, and the plugin feeds that
result back into the same Cursor turn. Cursor then finishes the answer and emits the authoritative
`turnEnded` usage record. Nothing is executed on the machine serving the gateway; execution stays
with the downstream coding client.

## Limitations

- **Fable 5 is text-only through Cursor.** All ten currently available Fable 5 variants, from low
  through max and in both thinking/non-thinking forms, accept text inference but emit only
  heartbeats when client tools are present. Tool-enabled Fable requests therefore fail immediately
  as request-scoped so CPA can fall back, instead of waiting for the stall timeout.
- **Streaming is replayed, not live.** The backend streams token by token, but each assistant phase
  is assembled before it is rendered. Tool calls return promptly, but text/reasoning deltas are
  replayed after that phase completes rather than forwarded token by token.
- **Native tool continuations are in-memory.** The live Cursor stream is held between Cursor's
  `tool_calls` response and the following tool result. When that stream is unavailable — after a
  restart, or because another CPA provider produced the tool call before falling back to Cursor —
  the plugin reconstructs the completed exchange as a fresh prompt. That preserves correctness and
  fallback reliability, but it cannot preserve Cursor's private intermediate reasoning state.
- **Conversations are flattened.** Completed prior messages are collapsed into a single prompt
  rather than encoded into Cursor's private conversation-state blob format. The active tool loop,
  however, stays on one live Cursor turn.
- **Configured tokens do not refresh.** A token supplied through `access_token` expires after
  about 60 days. Signing in from the panel yields a refresh token and is renewed automatically.

## Building

Requires Go with CGO enabled. The host and plugin must target the same OS and architecture.

```bash
make build            # builds bin/cursor.<ext> for the host platform
```

There is a live end-to-end test that runs a real turn and asserts real token counts. It is skipped
unless a credential is supplied:

```bash
go test ./...                                    # config and envelope tests, no credential needed
CURSOR_ACCESS_TOKEN=... CURSOR_MACHINE_ID=... CURSOR_MAC_MACHINE_ID=... go test -v ./...
```

Cross-building for Linux from another platform is easiest in Docker:

```bash
docker run --rm -v "$PWD":/src -w /src -e CGO_ENABLED=1 golang:1.26 \
  go build -buildmode=c-shared -o cursor.so .
```

## Compatibility

Built against the CLIProxyAPI plugin C ABI version 1, verified against CLIProxyAPI v7.2.137, and
against Cursor's agent backend as of Cursor 3.16.29 (2026-08-20).

This talks to an interface Cursor does not document or support. It can change without notice. See
[docs/protocol.md](docs/protocol.md) for what was verified and how to re-derive it.

## License

MIT
