package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestMCPStateHandshakeInitialAndResumedRun(t *testing.T) {
	client, done := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		write := func(message map[string]any) {
			raw, _ := json.Marshal(message)
			_, _ = w.Write(frame(raw))
			w.(http.Flusher).Flush()
		}
		stateReplies := map[float64]bool{}
		_ = readFrames(r.Body, func(_ byte, raw []byte) bool {
			var message map[string]any
			if json.Unmarshal(raw, &message) != nil {
				return true
			}
			if message["runRequest"] != nil {
				write(update("thinkingDelta", map[string]any{"text": "discovery"}))
				write(map[string]any{"execServerMessage": map[string]any{"mcpStateExecArgs": map[string]any{}}})
			}
			if exec, ok := message["execClientMessage"].(map[string]any); ok {
				if state, ok := exec["mcpStateExecResult"].(map[string]any); ok {
					success, _ := state["success"].(map[string]any)
					servers, _ := success["servers"].([]any)
					if len(servers) != 1 {
						t.Errorf("MCP state servers = %d", len(servers))
						return false
					}
					server := servers[0].(map[string]any)
					tools, _ := server["tools"].([]any)
					if server["serverIdentifier"] != "openai" || len(tools) != 1 || tools[0].(map[string]any)["toolName"] != "lookup" {
						t.Error("MCP state did not preserve the advertised tool catalog")
						return false
					}
					stateReplies[exec["id"].(float64)] = true
				}
			}
			if control, ok := message["execClientControlMessage"].(map[string]any); ok {
				close, _ := control["streamClose"].(map[string]any)
				id, _ := close["id"].(float64)
				switch id {
				case 0:
					if !stateReplies[0] {
						t.Error("MCP state stream closed without a reply")
						return false
					}
					write(map[string]any{"execServerMessage": map[string]any{"id": 1, "execId": "exec-1", "mcpArgs": map[string]any{"toolName": "lookup", "toolCallId": "call-1", "args": map[string]any{}}}})
				case 1:
					write(map[string]any{"execServerMessage": map[string]any{"id": 2, "mcpStateExecArgs": map[string]any{"serverIdentifiers": []string{"openai"}}}})
				case 2:
					if !stateReplies[2] {
						t.Error("Resumed MCP state stream closed without a reply")
						return false
					}
					write(update("textDelta", map[string]any{"text": "ok"}))
					write(update("turnEnded", map[string]any{"inputTokens": "12", "outputTokens": "1"}))
					return false
				}
			}
			return true
		})
	}))
	defer done()
	var tools []chatTool
	_ = json.Unmarshal([]byte(`[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]`), &tools)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	first, err := client.run(ctx, cancel, "test", "test-model", "", "lookup", "mcp-state", tools)
	if err != nil || first.ToolCall == nil {
		t.Fatalf("MCP state handshake must reach the client tool call: %v", err)
	}
	if first.Thinking != "discovery" {
		t.Fatalf("thinking before control request was lost: %q", first.Thinking)
	}
	pending := takePendingRun("test", "mcp-state", first.ToolCall.ID)
	if pending == nil {
		t.Fatal("tool call lost its pending stream")
	}
	defer pending.close()
	final, err := resumePendingRun(pending, toolResult{ToolCallID: first.ToolCall.ID, Content: json.RawMessage(`"tool result"`)})
	if err != nil || final.Text != "ok" || final.Usage.Input != 12 {
		t.Fatalf("MCP state handshake must also complete the resumed run: %v", err)
	}
}
