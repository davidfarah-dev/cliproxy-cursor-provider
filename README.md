# cliproxy-cursor-provider

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that exposes the models on a
Cursor subscription through the Cursor Agent CLI, so they can be reached from any
OpenAI-compatible client alongside your other providers.

CLIProxyAPI has no built-in Cursor provider ([issue #1399](https://github.com/router-for-me/CLIProxyAPI/issues/1399)),
and Cursor publishes no OpenAI-compatible inference endpoint of its own. This plugin bridges that
gap by driving the `cursor-agent` CLI, which authenticates with your existing Cursor account.

## Requirements

- CLIProxyAPI built with plugin support. Verify with:
  ```bash
  curl -sD - -o /dev/null http://127.0.0.1:8317/v0/management/plugins | grep -i x-cpa-support-plugin
  # X-Cpa-Support-Plugin: 1
  ```
- The [Cursor Agent CLI](https://cursor.com/docs/cli) installed and authenticated
  (`cursor-agent login`, or a `CURSOR_API_KEY`).
- A Cursor plan. Usage is drawn from your plan's included pools, not billed as a separate API.

## Install

Download the artifact for your platform from
[Releases](https://github.com/Cotal-AI/cliproxy-cursor-provider/releases) and place it in the
plugin directory. The plugin ID is the filename without its extension, so keep the name.

```
plugins/cursor-agent.so       # Linux
plugins/cursor-agent.dylib    # macOS
plugins/cursor-agent.dll      # Windows
```

Then enable it in `config.yaml`:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cursor-agent:
      enabled: true
      priority: 1
      binary: "cursor-agent"   # path to the CLI
      mode: "ask"              # ask | plan | agent
      workspace: ""            # optional working directory
      timeout_seconds: 600
      api_key: ""              # optional; empty uses the CLI's own login
```

Restart the proxy and confirm registration:

```bash
curl -s http://127.0.0.1:8317/v0/management/plugins \
  -H "Authorization: Bearer $MANAGEMENT_KEY" | jq '.plugins[] | select(.id=="cursor-agent")'
```

## Configuration

| Field | Default | Meaning |
| --- | --- | --- |
| `binary` | `cursor-agent` | Path to the Cursor Agent CLI. |
| `mode` | `ask` | Agent mode. `ask` and `plan` are read-only; `agent` can edit files. |
| `workspace` | *(empty)* | Directory the agent runs in. |
| `timeout_seconds` | `600` | Per-request timeout. |
| `api_key` | *(empty)* | Sets `CURSOR_API_KEY`. Leave empty to use the CLI's stored login. |

`mode` defaults to `ask` on purpose. `agent` mode lets the model edit files on the machine running
the proxy, which is rarely what you want from a shared gateway.

## Models

The model list is discovered at load time from `cursor-agent --list-models` and cached until the
plugin is reconfigured. If the CLI is missing or not logged in, **the plugin registers no models at
all** rather than advertising names the gateway would then fail to serve.

## Limitations

These are properties of the Cursor Agent CLI, not bugs in the plugin, but you should know them
before pointing production traffic at it.

- **No token counts.** The CLI's JSON output reports `duration_ms` and `duration_api_ms` but no
  token usage. Usage is therefore reported as zero rather than estimated, so request counts,
  latency, model and success/failure are accurate in downstream dashboards while token totals are
  absent. Inventing numbers for a spend dashboard would be worse than a gap.
- **Streaming is replayed, not live.** The plugin executor interface returns its chunks in one
  batch, so a `stream: true` request runs to completion and is then re-emitted as SSE. The response
  is correct; the timing is not incremental.
- **No tool calling.** OpenAI-style `tools` / `tool_choice` are not forwarded. The CLI runs its own
  agent loop with its own tools.
- **Conversations are flattened.** The CLI takes a single prompt, so a `messages` array is collapsed
  into one prompt string rather than replayed as a multi-turn exchange.

## Building

Requires Go with CGO enabled. The host and plugin must target the same OS and architecture.

```bash
make build            # builds bin/cursor-agent.<ext> for the host platform
```

Cross-building for Linux from another platform is easiest in Docker:

```bash
docker run --rm -v "$PWD":/src -w /src -e CGO_ENABLED=1 golang:1.26 \
  go build -buildmode=c-shared -o cursor-agent.so .
```

## Compatibility

Built against the CLIProxyAPI plugin C ABI version 1 and verified against CLIProxyAPI v7.2.136.

## License

MIT
