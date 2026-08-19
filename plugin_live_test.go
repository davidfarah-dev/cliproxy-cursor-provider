package main

// Live end-to-end test through the plugin's own dispatch path. Skipped unless a
// real credential is supplied, so it never runs in CI:
//
//	CURSOR_ACCESS_TOKEN=... CURSOR_MACHINE_ID=... CURSOR_MAC_MACHINE_ID=... \
//	  go test -run TestLive -v

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"
)

func configure(t *testing.T) {
	t.Helper()
	token := os.Getenv("CURSOR_ACCESS_TOKEN")
	if token == "" {
		t.Skip("CURSOR_ACCESS_TOKEN unset; skipping live test")
	}
	body, _ := json.Marshal(map[string]any{"config": map[string]any{
		"access_token":    token,
		"machine_id":      os.Getenv("CURSOR_MACHINE_ID"),
		"mac_machine_id":  os.Getenv("CURSOR_MAC_MACHINE_ID"),
		"timeout_seconds": 180,
	}})
	applyConfig(body)
}

func decode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code, Message string
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("envelope: %v (%s)", err, raw)
	}
	if !env.OK {
		t.Fatalf("plugin returned error: %+v", env.Error)
	}
	out := map[string]any{}
	_ = json.Unmarshal(env.Result, &out)
	return out
}

func TestLiveModelRegistration(t *testing.T) {
	configure(t)
	reg := modelRegistration()
	models, _ := reg["Models"].([]modelInfo)
	if len(models) == 0 {
		t.Fatal("no models registered; expected the account's usable model list")
	}
	t.Logf("registered %d models; first=%s last=%s",
		len(models), models[0].ID, models[len(models)-1].ID)
}

func TestLiveChatCompletion(t *testing.T) {
	configure(t)
	if len(discoverModels()) == 0 {
		t.Fatal("no models discovered")
	}

	payload, _ := json.Marshal(map[string]any{
		"model":    "composer-2.5",
		"messages": []map[string]string{{"role": "user", "content": "Reply with exactly: pong"}},
	})
	body, _ := json.Marshal(map[string]any{
		"Model": "composer-2.5", "Format": "chat-completions", "Payload": payload,
	})

	res := decode(t, execute(body, false))
	rawPayload, ok := res["Payload"].(string)
	if !ok {
		t.Fatalf("no Payload in result: %+v", res)
	}
	// Payload is base64 in JSON because it is []byte on the Go side.
	var completion struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	decoded, err := base64Decode(rawPayload)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if err := json.Unmarshal(decoded, &completion); err != nil {
		t.Fatalf("parse completion: %v (%s)", err, decoded)
	}
	if len(completion.Choices) == 0 || completion.Choices[0].Message.Content == "" {
		t.Fatalf("empty completion: %s", decoded)
	}
	t.Logf("content  = %q", completion.Choices[0].Message.Content)
	t.Logf("usage    = prompt=%d completion=%d total=%d",
		completion.Usage.PromptTokens, completion.Usage.CompletionTokens, completion.Usage.TotalTokens)

	// The whole point of the native client: real token counts, not zeros.
	if completion.Usage.PromptTokens == 0 && completion.Usage.CompletionTokens == 0 {
		t.Error("usage is all zeros; the backend's turnEnded counts were not propagated")
	}
	if completion.Usage.TotalTokens != completion.Usage.PromptTokens+completion.Usage.CompletionTokens {
		t.Error("total_tokens is not the sum of prompt and completion")
	}
}

func base64Decode(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }
