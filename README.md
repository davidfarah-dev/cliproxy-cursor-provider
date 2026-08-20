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
[Releases](https://github.com/Cotal-AI/cliproxy-cursor-provider/releases) and place it in the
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

The figures come from `aiserver.v1.DashboardService/GetAggregatedUsageEvents`, the same call
Cursor's own dashboard makes. The older `GET /auth/usage` endpoint is deliberately not used: it
still answers, and it reports a single legacy `gpt-4` bucket that has read zero for a long time,
so a quota page built on it looks healthy and tells you nothing.

## Sharing a model id with another provider

CLIProxyAPI pools every credential that can serve a model id and moves to the next one when a
credential is spent or rate limited. Cursor names its models differently from the providers it
resells, so the ids do not line up on their own. `model_aliases` registers this account under
the id another provider already serves:

```yaml
    cursor:
      model_aliases: "grok-4.6=cursor-grok-4.5-high, claude-opus-5=claude-opus-5-thinking-high"
```

A request for `grok-4.6` can then be served by your xAI credential or by Cursor, and when one is
exhausted the other takes it with no client change. An alias is only advertised when the account
actually has the model behind it, and the reply names the id the client asked for.

## Configuration

| Field | Default | Meaning |
| --- | --- | --- |
| `access_token` | *(none)* | Cursor session token. Without it the plugin registers no models. |
| `machine_id` | *(empty)* | `telemetry.machineId`; feeds the request checksum. |
| `mac_machine_id` | *(empty)* | `telemetry.macMachineId`. |
| `timeout_seconds` | `600` | Per-request timeout. |

The host delivers this block to the plugin as YAML, not as JSON. A plugin that reads it as a
JSON object silently runs with no credential: it registers no models and refuses every request.
`TestApplyConfigReadsHostYAML` pins the envelope a running host actually sends.

## Models

Each signed-in account contributes its own catalog, fetched from the backend's own
`GetUsableModels` (204 models on a current Ultra plan). If a credential is absent or the backend
refuses, **that account registers no models at all** rather than advertising names the gateway
would then fail to serve.

Cursor enumerates each reasoning effort and speed combination as its own model id, which is why
the list is long: `claude-opus-5-low`, `claude-opus-5-thinking-high`, `claude-opus-5-medium-fast`
and so on are separate entries in Cursor's own catalog, not something this plugin generates.

## Token accounting

Token counts are the backend's own, read from the `turnEnded` frame that closes each turn. They
are not estimated. Alongside `prompt_tokens` / `completion_tokens` / `total_tokens`, cached tokens
are reported as `prompt_tokens_details.cached_tokens` and reasoning as
`completion_tokens_details.reasoning_tokens`, so nothing the backend counts is dropped on the way
out.

## Reasoning

When the backend streams reasoning, it is forwarded as `reasoning_content` on the message and as a
`reasoning_content` delta in the stream, ahead of the answer it explains.

Reasoning is emitted per request, not per model, and nothing has to be enabled to get it. There is
no switch: the `thinking_details` field on the model descriptor is an empty message that Cursor's
own client never sets. The model decides, and it decides on difficulty, so a `-thinking-` model id
answering an easy question returns no reasoning at all and `reasoning_tokens: 0`. Measured on the
same build, `gpt-5.6-sol-high` produced 87 thinking deltas and 98 reasoning tokens on a hard
arithmetic problem, and zero on a riddle. If you are testing this path, ask something hard.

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

## Limitations

- **Streaming is replayed, not live.** The backend streams token by token, but a turn is
  assembled before it is rendered, so a `stream: true` request runs to completion and is then
  re-emitted as SSE. The response is correct; the timing is not incremental.
- **No tool calling.** OpenAI-style `tools` / `tool_choice` are not forwarded. The backend runs its
  own agent loop and asks the *client* to execute tools; this plugin never answers those requests,
  so nothing is executed on the machine serving the gateway. A model that asks for a tool anyway
  can never finish its turn, so the request fails loudly naming the tool it wanted, rather than
  returning the half sentence it managed before it stopped.
- **Conversations are flattened.** A `messages` array is collapsed into a single prompt rather than
  replayed as a multi-turn exchange.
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

Built against the CLIProxyAPI plugin C ABI version 1, verified against CLIProxyAPI v7.2.136, and
against Cursor's agent backend as of Cursor 3.16.29 (2026-08-20).

This talks to an interface Cursor does not document or support. It can change without notice. See
[docs/protocol.md](docs/protocol.md) for what was verified and how to re-derive it.

## License

MIT
