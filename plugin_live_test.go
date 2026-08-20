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

// A thinking model must deliver its reasoning to the client, not have it read
// off the wire and dropped. This asserts on the shipped OpenAI shape, so it
// fails if the reasoning is captured but never rendered.
func TestLiveThinkingReachesTheClient(t *testing.T) {
	configure(t)

	// The model decides whether to reason, and it decides on difficulty, so the
	// prompt has to be hard enough to earn any. An easy question returns no
	// reasoning on a thinking model and would make this test pass or fail on
	// the question rather than on the plumbing.
	const model = "gpt-5.6-sol-high"
	payload, _ := json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]string{{
			"role":    "user",
			"content": "Find the smallest positive integer n such that n! has exactly 100 trailing zeros in base 10. Show your reasoning.",
		}},
	})
	body, _ := json.Marshal(map[string]any{"Model": model, "Payload": payload})

	res := decode(t, execute(body, false))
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
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			CompletionTokensDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatalf("parse completion: %v (%s)", err, raw)
	}
	if len(completion.Choices) == 0 {
		t.Fatalf("no choices: %s", raw)
	}

	answer := completion.Choices[0].Message.Content
	reasoning := completion.Choices[0].Message.ReasoningContent
	t.Logf("content   = %q", answer)
	t.Logf("reasoning = %d chars, first 160: %q", len(reasoning), truncateForLog(reasoning, 160))
	t.Logf("reasoning tokens reported = %d", completion.Usage.CompletionTokensDetails.ReasoningTokens)

	if reasoning == "" {
		t.Error("reasoning_content is empty; the backend's thinking was captured and dropped")
	}
	if answer == "" {
		t.Error("content is empty")
	}

	// Streaming must carry it too, or the same answer loses its reasoning
	// depending only on how it was requested.
	streamRes := decode(t, execute(body, true))
	chunks, _ := streamRes["chunks"].([]any)
	var sawReasoning bool
	for _, chunk := range chunks {
		entry, _ := chunk.(map[string]any)
		encodedChunk, _ := entry["Payload"].(string)
		decodedChunk, _ := base64.StdEncoding.DecodeString(encodedChunk)
		if strings.Contains(string(decodedChunk), "reasoning_content") {
			sawReasoning = true
		}
	}
	if !sawReasoning {
		t.Error("no reasoning_content in the streamed chunks")
	}
}

func truncateForLog(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "..."
}
