package main

// Live end-to-end test through the plugin's own dispatch path. Skipped unless a
// real credential is supplied, so it never runs unattended:
//
//	CURSOR_ACCESS_TOKEN=... CURSOR_MACHINE_ID=... CURSOR_MAC_MACHINE_ID=... \
//	  go test -run TestLive -v

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// configure feeds the plugin a real credential the way the host would.
func configure(t *testing.T) {
	t.Helper()
	token := os.Getenv("CURSOR_ACCESS_TOKEN")
	if token == "" {
		t.Skip("CURSOR_ACCESS_TOKEN unset; skipping live test")
	}
	// Configure through the same envelope the host uses, so this exercises the
	// real path rather than a shape convenient to the test.
	block := fmt.Sprintf("access_token: %q\nmachine_id: %q\nmac_machine_id: %q\ntimeout_seconds: 180\n",
		token, os.Getenv("CURSOR_MACHINE_ID"), os.Getenv("CURSOR_MAC_MACHINE_ID"))
	if err := applyConfig(reconfigureBody(block)); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
}

// decode unwraps the plugin's reply envelope, failing the test on a refusal.
func decode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *envelopeError  `json:"error"`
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

	models := configuredModels()
	if len(models) == 0 {
		t.Fatal("no models registered; expected the account's usable model list")
	}
	t.Logf("registered %d models; first=%s last=%s",
		len(models), models[0].ID, models[len(models)-1].ID)
}

func TestLiveChatCompletion(t *testing.T) {
	configure(t)

	const model = "composer-2.5"
	payload, _ := json.Marshal(map[string]any{
		"model":    model,
		"messages": []map[string]string{{"role": "user", "content": "Reply with exactly: pong"}},
	})
	body, _ := json.Marshal(map[string]any{"Model": model, "Payload": payload})

	res := decode(t, execute(body, false))
	// Payload is base64 in JSON because it is []byte on the Go side.
	encoded, ok := res["Payload"].(string)
	if !ok {
		t.Fatalf("no Payload in result: %+v", res)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}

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
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatalf("parse completion: %v (%s)", err, raw)
	}
	if len(completion.Choices) == 0 || completion.Choices[0].Message.Content == "" {
		t.Fatalf("empty completion: %s", raw)
	}
	t.Logf("content = %q", completion.Choices[0].Message.Content)
	t.Logf("usage   = prompt=%d completion=%d total=%d",
		completion.Usage.PromptTokens, completion.Usage.CompletionTokens, completion.Usage.TotalTokens)

	// The whole point of the native client: real token counts, not zeros.
	if completion.Usage.PromptTokens == 0 && completion.Usage.CompletionTokens == 0 {
		t.Error("usage is all zeros; the backend's turnEnded counts were not propagated")
	}
	if completion.Usage.TotalTokens != completion.Usage.PromptTokens+completion.Usage.CompletionTokens {
		t.Error("total_tokens is not the sum of prompt and completion")
	}
}

// The login flow, driven through the plugin's own dispatch path. This does not
// complete a sign-in (that needs a browser); it proves the URL is real and the
// poll endpoint accepts the verifier and reports the flow as still pending
// rather than rejecting it. A malformed challenge or verifier fails here.
func TestLiveLoginStartAndPoll(t *testing.T) {
	if os.Getenv("CURSOR_LIVE_LOGIN") == "" {
		t.Skip("CURSOR_LIVE_LOGIN unset; skipping live login probe")
	}

	start := decode(t, handleMethod("auth.login.start", nil))
	loginURL, _ := start["URL"].(string)
	state, _ := start["State"].(string)
	if !strings.Contains(loginURL, "https://cursor.com/loginDeepControl?challenge=") {
		t.Fatalf("unexpected login URL: %q", loginURL)
	}
	if state == "" {
		t.Fatal("login start returned no state to poll with")
	}
	t.Logf("login URL = %s", loginURL)

	body, _ := json.Marshal(map[string]any{"Provider": "cursor", "State": state})
	poll := decode(t, handleMethod("auth.login.poll", body))
	status, _ := poll["Status"].(string)
	message, _ := poll["Message"].(string)
	t.Logf("poll status = %q message = %q", status, message)

	// Nobody has opened the browser, so the only correct answer is "pending".
	// "error" means the backend rejected our verifier or the request shape.
	if status != "pending" {
		t.Fatalf("poll returned %q (%s); want pending", status, message)
	}
}
