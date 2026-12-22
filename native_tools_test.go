package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestNativeToolRejectionContinuesWithCallerMCPTool(t *testing.T) {
	for _, test := range []struct {
		kind, result, variant string
		args                  map[string]any
	}{
		{"readArgs", "readResult", "error", map[string]any{"path": "/caller/file.txt"}},
		{"shellArgs", "shellResult", "spawnError", map[string]any{"command": "exit 7", "workingDirectory": "/caller"}},
		{"shellStreamArgs", "shellStream", "rejected", map[string]any{"command": "exit 7", "workingDirectory": "/caller"}},
	} {
		t.Run(test.kind, func(t *testing.T) {
			rejected, called, returned := false, false, false
			client, done := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/connect+json")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				write := func(message any) { b, _ := json.Marshal(message); _, _ = w.Write(frame(b)); w.(http.Flusher).Flush() }
				_ = readFrames(r.Body, func(_ byte, raw []byte) bool {
					var message map[string]any
					if json.Unmarshal(raw, &message) != nil {
						return true
					}
					if message["runRequest"] != nil {
						write(map[string]any{"execServerMessage": map[string]any{"id": 7, "execId": "native-7", test.kind: test.args}})
					}
					if reply, ok := message["execClientMessage"].(map[string]any); ok {
						if reply["id"] == float64(7) {
							result, _ := reply[test.result].(map[string]any)
							detail, _ := result[test.variant].(map[string]any)
							reason, _ := detail["error"].(string)
							if test.variant == "rejected" {
								reason, _ = detail["reason"].(string)
							}
							if reply["execId"] != "native-7" || !strings.Contains(reason, "advertised MCP tool") {
								t.Error("native rejection lost its execution identity or recovery instruction")
								return false
							}
							rejected = true
						} else if reply["id"] == float64(8) {
							result, _ := reply["mcpResult"].(map[string]any)
							success, _ := result["success"].(map[string]any)
							raw, _ := json.Marshal(success["content"])
							if !bytes.Contains(raw, []byte("exit status 7")) {
								t.Error("caller output was not preserved")
								return false
							}
							returned = true
						}
					}
					if control, ok := message["execClientControlMessage"].(map[string]any); ok {
						close, _ := control["streamClose"].(map[string]any)
						if close["id"] == float64(7) {
							if !rejected {
								t.Error("native execution closed before rejection")
								return false
							}
							called = true
							write(map[string]any{"execServerMessage": map[string]any{"id": 8, "execId": "mcp-8", "mcpArgs": map[string]any{"toolName": "exec_command", "toolCallId": "caller-8", "args": map[string]any{"cmd": "exit 7"}}}})
						} else if close["id"] == float64(8) {
							if !returned {
								t.Error("caller tool closed before result")
								return false
							}
							write(update("textDelta", map[string]any{"text": "Command failed with exit status 7"}))
							write(update("turnEnded", map[string]any{"inputTokens": "10", "outputTokens": "2"}))
							return false
						}
					}
					return true
				})
			}))
			defer done()
			var tools []chatTool
			_ = json.Unmarshal([]byte(`[{"type":"function","function":{"name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}}}]`), &tools)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			first, err := client.run(ctx, cancel, "native-test", "test-model", "", "use caller tools", "native-run", tools)
			if err != nil || first.ToolCall == nil {
				t.Fatalf("native rejection must continue to a caller tool: %v", err)
			}
			if !rejected || !called || first.ToolCall.Name != "exec_command" {
				t.Fatal("native tool was not rejected before the MCP handoff")
			}
			pending := takePendingRun("native-test", "native-run", first.ToolCall.ID)
			if pending == nil {
				t.Fatal("caller tool lost its continuation")
			}
			defer pending.close()
			final, err := resumePendingRun(pending, toolResult{ToolCallID: first.ToolCall.ID, Content: json.RawMessage(`"exit status 7"`)})
			if err != nil || final.Text != "Command failed with exit status 7" || final.Usage.Input != 10 {
				t.Fatalf("MCP result must complete the original stream: %v", err)
			}
		})
	}
}

func TestUnsupportedNativeExecutionFailsWithoutWaiting(t *testing.T) {
	b := frame([]byte(`{"execServerMessage":{"id":1,"computerUseArgs":{"action":"click"}}}`))
	pending := &pendingRun{body: io.NopCloser(bytes.NewReader(b))}
	_, _, err := pending.readServerPhase(nil)
	if err == nil || !strings.Contains(err.Error(), "computerUseArgs") {
		t.Fatalf("unsupported native execution must fail explicitly: %v", err)
	}
}
