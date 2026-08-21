package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFlattenMessagesPreservesToolExchange(t *testing.T) {
	var messages []chatMessage
	raw := `[
		{"role":"system","content":"top rule"},
		{"role":"user","content":"run it"},
		{"role":"assistant","content":"","tool_calls":[{"id":"call-1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf ok\"}"}}]},
		{"role":"tool","name":"bash","tool_call_id":"call-1","content":"ok"},
		{"role":"system","content":"continue from the completed result"}
	]`
	if err := json.Unmarshal([]byte(raw), &messages); err != nil {
		t.Fatal(err)
	}
	prompt := flattenMessages(messages)
	for _, want := range []string{
		"top rule",
		"User: run it",
		"Assistant requested tool bash (call call-1) with arguments: {\"command\":\"printf ok\"}",
		"Tool result from bash (call call-1): ok",
		"System: continue from the completed result",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt does not contain %q:\n%s", want, prompt)
		}
	}
}

func TestForeignToolResultCanBeReconstructed(t *testing.T) {
	var chat chatRequest
	if err := json.Unmarshal([]byte(`{
		"model":"test-model",
		"messages":[
			{"role":"user","content":"run it"},
			{"role":"assistant","content":"","tool_calls":[{"id":"foreign-call","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf ok\"}"}}]},
			{"role":"tool","tool_call_id":"foreign-call","content":"ok"}
		]
	}`), &chat); err != nil {
		t.Fatal(err)
	}
	prompt := flattenMessages(append(chat.Messages, chatMessage{
		Role: "system", Content: json.RawMessage(`"continue from the completed result"`),
	}))
	if !strings.Contains(prompt, "Tool result (call foreign-call): ok") {
		t.Fatalf("foreign result missing from reconstructed prompt: %s", prompt)
	}
}
