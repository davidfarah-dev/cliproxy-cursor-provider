# cliproxy-cursor-provider

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that serves the models on a
Cursor subscription to any OpenAI-compatible client, alongside your other providers. Pure Go —
no CLI, no subprocess; it speaks Cursor's agent backend directly
([wire contract](docs/protocol.md)).

## Install

Download your platform's archive from
[Releases](https://github.com/davidfarah2003/cliproxy-cursor-provider/releases) and place the
library in the plugin directory, keeping the name (`cursor.so` / `cursor.dylib` / `cursor.dll`).

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cursor:
      enabled: true
      priority: 1
```

Restart the proxy and sign in to Cursor from the plugin's entry in the management panel. The
account's models register immediately and show up under **Auth Files** like any first-party
provider. For headless installs, set `access_token` in the plugin config instead (the token from
`cursorAuth/accessToken` in Cursor's `state.vscdb`; expires after ~60 days, panel sign-in
refreshes automatically) and create the marker `auths/cursor.json` containing `{"type":"cursor"}`.

## What you get

- **Canonical model ids.** Cursor's effort-suffixed variants fold onto one family id:
  `claude-opus-5-thinking-high` and friends are served as `opus-5`, selected by the standard
  `reasoning_effort` field. Model metadata (context, output, modalities) comes from each model
  owner's catalog via [models.dev](https://models.dev); unknown models stay unspecified rather
  than inheriting invented limits.
- **Shared routing and fallback.** A model id served by both a first-party credential and Cursor
  is pooled; Cursor defaults to priority `-100`, so subscriptions are used first and Cursor picks
  up when they are spent or cooling — with no client-visible model change.
- **Real accounting.** Inference is served through a loopback OpenAI endpoint so the gateway's
  own executor records usage: real input/output/cached/reasoning token counts in the usage queue,
  from the backend's own `turnEnded` frames. Session-affinity headers map deterministically onto
  Cursor's session ids, preserving prompt-cache locality.
- **Tool calling.** OpenAI tools are published to Cursor as MCP definitions; tool calls come back
  as normal `tool_calls` completions and results resume the same live Cursor turn. The bridge answers
  Cursor's MCP-state refresh handshake before a tool call or continuation. Tool execution
  stays with your coding client, never the gateway host. Stalled turns abort after 30s and are
  classified request-scoped, so CPA retries or falls back without cooling the credential.
- **Quota page.** A **Cursor Quota** panel page shows each account's plan, subscription state,
  and a per-model cost table — read from the same `DashboardService` call Cursor's own dashboard
  uses.

![Cursor Quota page](docs/images/cursor-quota.png)

## Configuration

| Field | Default | Meaning |
| --- | --- | --- |
| `access_token` | *(none)* | Cursor session token for headless setups. |
| `machine_id`, `mac_machine_id` | *(empty)* | Device identity; feeds the request checksum. |
| `timeout_seconds` | `600` | Per-request timeout. |
| `credential_priority` | `-100` | CPA priority tier. |
| `model_aliases` | *(none)* | Exceptional `alias=cursor-model` renames; effort folding is automatic. |
| `client_version` | `3.35.11` | Cursor version to present. Set it to a current one when Cursor answers "Update Required". |

## Limitations

- **Fable 5 is text-only**: every variant stalls with client tools present, so tool-enabled Fable
  requests fail fast and fall back.
- **Streaming is replayed**: each assistant phase is assembled before rendering, not forwarded
  token by token.
- **Prior conversation is flattened** into a prompt (the active tool loop stays on one live
  Cursor turn); after a restart or cross-provider fallback, tool continuations are reconstructed
  without Cursor's private reasoning state.

## Building

Go with CGO; host and plugin must match OS/arch. `make build`, or in Docker for Linux:

```bash
docker run --rm -v "$PWD":/src -w /src -e CGO_ENABLED=1 golang:1.26 \
  go build -buildmode=c-shared -o cursor.so .
```

`go test ./...` runs without credentials; supplying `CURSOR_ACCESS_TOKEN` (+ machine ids) enables
a live end-to-end test with real token counts.

## Compatibility

Plugin C ABI v1, verified against CLIProxyAPI v8.1.35 and Cursor 3.35.11 (2026-12-22). This
talks to an interface Cursor does not document; see [docs/protocol.md](docs/protocol.md) for what
was verified and how to re-derive it.

## License

MIT
