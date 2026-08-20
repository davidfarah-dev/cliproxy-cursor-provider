package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// chatRequest is the subset of the chat-completions body this plugin honours.
type chatRequest struct {
	Model           string        `json:"model"`
	ReasoningEffort string        `json:"reasoning_effort"`
	Messages        []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// runChat runs one turn for a credential and returns the model name to echo,
// the completion id, and the result.
//
// The reply names the model the client asked for, not the one an alias resolved
// to, so an alias is invisible to the caller.
func runChat(stored storedAuth, chat chatRequest, requestedModel string) (string, string, runResult, error) {
	rememberCredential(stored)

	requested := strings.TrimSpace(requestedModel)
	if requested == "" {
		requested = chat.Model
	}
	prompt := flattenMessages(chat.Messages)
	if prompt == "" {
		return "", "", runResult{}, errors.New("no prompt content in messages")
	}

	ctx, cancel := requestContext(snapshot().timeout())
	defer cancel()

	res, err := clientFor(stored).run(ctx, requested, chat.ReasoningEffort, prompt)
	if err != nil {
		return "", "", runResult{}, err
	}
	return requested, "chatcmpl-" + newUUID(), res, nil
}

// flattenMessages collapses an OpenAI message array into a single prompt. The
// agent backend takes one user message per turn rather than a conversation
// array, so a multi-turn exchange is rendered as labelled text.
func flattenMessages(messages []chatMessage) string {
	var b strings.Builder
	for _, m := range messages {
		text := contentText(m.Content)
		if text == "" {
			continue
		}
		switch m.Role {
		case "system":
			b.WriteString(text)
		case "user":
			b.WriteString("\n\nUser: ")
			b.WriteString(text)
		case "assistant":
			b.WriteString("\n\nAssistant: ")
			b.WriteString(text)
		default:
			b.WriteString("\n\n")
			b.WriteString(text)
		}
	}
	return strings.TrimSpace(b.String())
}

// contentText handles both the string and the content-part array forms of an
// OpenAI message body.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// completionJSON renders the finished turn. Token counts are the backend's own,
// read from the frame that closes the turn, not estimated.
//
// Reasoning is carried on the message as reasoning_content, the field
// OpenAI-compatible clients already read for it. Cursor streams it separately
// from the answer, and dropping it would throw away work the account was
// billed for: the backend counts reasoning tokens whether or not anyone
// forwards the text.
func completionJSON(model, id string, res runResult) []byte {
	message := map[string]any{"role": "assistant", "content": res.Text}
	if res.Thinking != "" {
		message["reasoning_content"] = res.Thinking
	}

	raw, _ := json.Marshal(map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": "stop",
		}},
		"usage": usageBlock(res.Usage),
	})
	return raw
}

// usageBlock renders what the backend reported for one turn. The gateway reads
// this to account for the request, so every bucket the backend gives is passed
// through under the name the gateway parses.
func usageBlock(u tokenUsage) map[string]any {
	block := map[string]any{
		"prompt_tokens":     u.Input,
		"completion_tokens": u.Output,
		"total_tokens":      u.Input + u.Output,
	}
	if u.Reasoning > 0 {
		block["completion_tokens_details"] = map[string]int{"reasoning_tokens": u.Reasoning}
	}
	if u.CacheRead > 0 || u.CacheWrite > 0 {
		details := map[string]int{}
		if u.CacheRead > 0 {
			details["cached_tokens"] = u.CacheRead
		}
		if u.CacheWrite > 0 {
			details["cache_write_tokens"] = u.CacheWrite
		}
		block["prompt_tokens_details"] = details
	}
	return block
}

// streamFrames renders the answer as SSE frames.
//
// The backend does stream, and the turn is already finished by the time it can
// be rendered here, so this replays a completed run: the response is correct,
// the timing is not incremental.
func streamFrames(model, id string, res runResult) [][]byte {
	created := time.Now().Unix()
	frame := func(body map[string]any) []byte {
		body["id"] = id
		body["object"] = "chat.completion.chunk"
		body["created"] = created
		body["model"] = model
		raw, _ := json.Marshal(body)
		return []byte("data: " + string(raw) + "\n\n")
	}
	delta := func(d map[string]any, finish any) []byte {
		return frame(map[string]any{"choices": []map[string]any{{
			"index":         0,
			"delta":         d,
			"finish_reason": finish,
		}}})
	}

	frames := [][]byte{delta(map[string]any{"role": "assistant"}, nil)}
	// Reasoning precedes the answer, in the order the backend produced it, so a
	// client that renders reasoning_content sees it before the content it
	// explains rather than after.
	if res.Thinking != "" {
		frames = append(frames, delta(map[string]any{"reasoning_content": res.Thinking}, nil))
	}
	frames = append(frames,
		delta(map[string]any{"content": res.Text}, nil),
		delta(map[string]any{}, "stop"),
		// A usage frame, the way include_usage renders one. Without it the
		// gateway records the request with no tokens against it.
		frame(map[string]any{"choices": []map[string]any{}, "usage": usageBlock(res.Usage)}),
		[]byte("data: [DONE]\n\n"),
	)
	return frames
}
