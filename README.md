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
- A Cursor plan, and a session token from it (below). Usage is drawn from your plan's included
  pools, not billed as a separate API.

## Getting a token

The credential is the session JWT that Cursor itself uses. On a machine where you are signed in to
Cursor:

```bash
# macOS
DB="$HOME/Library/Application Support/Cursor/User/globalStorage/state.vscdb"
sqlite3 "$DB" "SELECT value FROM ItemTable WHERE key='cursorAuth/accessToken';"

# the two ids that feed the request checksum
python3 -c "import json,os;d=json.load(open(os.path.expanduser('~/Library/Application Support/Cursor/User/globalStorage/storage.json')));print(d['telemetry.machineId']);print(d['telemetry.macMachineId'])"
```

It is a WorkOS session token valid roughly 60 days. Treat it as a password: it grants full use of
the account's model quota.

Cursor publishes no OAuth flow a third party can drive, so this plugin does not declare the host's
`auth_provider` capability and the management panel shows no login button for it. The token is
configured, not brokered.

## Install

Download the artifact for your platform from
[Releases](https://github.com/Cotal-AI/cliproxy-cursor-provider/releases) and place it in the
plugin directory. The plugin ID is the filename without its extension, so keep the name.

```
plugins/cursor.so       # Linux
plugins/cursor.dylib    # macOS
plugins/cursor.dll      # Windows
```

Then enable it in `config.yaml`:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cursor:
      enabled: true
      priority: 1
      access_token: "eyJ..."     # required
      machine_id: ""             # telemetry.machineId
      mac_machine_id: ""         # telemetry.macMachineId
      timeout_seconds: 600
```

CLIProxyAPI builds one client per auth entry, and a provider with no entry
registers no models however well it is configured. This plugin's credential lives in
`config.yaml`, so its auth entry is just a marker naming the provider. Create it once:

```bash
echo '{"type":"cursor"}' > auths/cursor.json    # path from auth-dir in config.yaml
```

Restart the proxy and confirm registration:

```bash
curl -s http://127.0.0.1:8317/v0/management/plugins \
  -H "Authorization: Bearer $MANAGEMENT_KEY" | jq '.plugins[] | select(.id=="cursor")'
```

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

The model list is fetched at load time from the backend's own `GetUsableModels` (204 models on a
current Ultra plan) and cached until the plugin is reconfigured. If no token is set or the backend
refuses, **the plugin registers no models at all** rather than advertising names the gateway would
then fail to serve.

## Token accounting

Token counts are the backend's own, read from the `turnEnded` frame that closes each turn, and
reported as `prompt_tokens` / `completion_tokens` / `total_tokens`. They are not estimated. Cache
read/write and reasoning counts are available on the wire and are not currently surfaced through
the OpenAI shape, which has nowhere to put them.

## Limitations

- **Streaming is replayed, not live.** The backend streams token by token, but CLIProxyAPI's
  plugin executor interface returns its chunks in one batch, so a `stream: true` request runs to
  completion and is then re-emitted as SSE. The response is correct; the timing is not
  incremental. This is a host interface limit, not a protocol one.
- **No tool calling.** OpenAI-style `tools` / `tool_choice` are not forwarded. The backend runs its
  own agent loop and asks the *client* to execute tools; this plugin never answers those requests,
  so nothing is executed on the machine serving the gateway.
- **Conversations are flattened.** A `messages` array is collapsed into a single prompt rather than
  replayed as a multi-turn exchange.
- **The credential expires.** The session token is valid about 60 days and is not auto-refreshed
  yet; a refresh token exists on the wire and rotation is not implemented.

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
