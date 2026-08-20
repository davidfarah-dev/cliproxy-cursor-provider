package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// chatRequest is the subset of the chat-completions body this plugin honours.
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func execute(body []byte, stream bool) []byte {
	var req pluginapi.ExecutorRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return errorEnvelope("invalid_request", "decode executor request: "+err.Error())
	}

	// The credential rides with the request: the host passes the auth record the
	// scheduler picked. A configured token stands in for headless installs that
	// never signed in.
	stored, err := resolveCredential(req.StorageJSON)
	if err != nil {
		return errorEnvelope("not_configured", err.Error())
	}
	rememberCredential(stored)

	var chat chatRequest
	if err := json.Unmarshal(req.Payload, &chat); err != nil {
		return errorEnvelope("invalid_request", "decode chat-completions payload: "+err.Error())
	}

	requested := req.Model
	if requested == "" {
		requested = chat.Model
	}
	prompt := flattenMessages(chat.Messages)
	if prompt == "" {
		return errorEnvelope("invalid_request", "no prompt content in messages")
	}

	ctx, cancel := requestContext(snapshot().timeout())
	defer cancel()

	res, err := clientFor(stored).run(ctx, resolveModel(requested), prompt)
	if err != nil {
		return errorEnvelope("upstream_error", err.Error())
	}

	// The reply names the model the client asked for, not the one an alias
	// resolved to, so an alias is invisible to the caller.
	id := "chatcmpl-" + newUUID()
	if !stream {
		return okEnvelope(pluginapi.ExecutorResponse{
			Payload: completionJSON(requested, id, res),
			Headers: http.Header{"Content-Type": []string{"application/json"}},
		})
	}
	return okEnvelope(map[string]any{
		"headers": http.Header{"Content-Type": []string{"text/event-stream"}},
		"chunks":  streamChunks(requested, id, res),
	})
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

	usage := map[string]any{
		"prompt_tokens":     res.Usage.Input,
		"completion_tokens": res.Usage.Output,
		"total_tokens":      res.Usage.Input + res.Usage.Output,
	}
	if res.Usage.Reasoning > 0 {
		usage["completion_tokens_details"] = map[string]int{"reasoning_tokens": res.Usage.Reasoning}
	}
	if res.Usage.CacheRead > 0 {
		usage["prompt_tokens_details"] = map[string]int{"cached_tokens": res.Usage.CacheRead}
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
		"usage": usage,
	})
	return raw
}

// streamChunks renders the answer as SSE. The host's executor interface takes
// its chunks in one batch, so this replays a finished run rather than emitting
// live deltas: the response is correct, the timing is not incremental. That is
// a limit of the host interface, not of the backend, which does stream.
func streamChunks(model, id string, res runResult) []map[string]any {
	created := time.Now().Unix()
	frame := func(delta map[string]any, finish any) map[string]any {
		raw, _ := json.Marshal(map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		})
		return map[string]any{"Payload": []byte("data: " + string(raw) + "\n\n")}
	}
	chunks := []map[string]any{frame(map[string]any{"role": "assistant"}, nil)}
	// Reasoning precedes the answer, in the order the backend produced it, so a
	// client that renders reasoning_content sees it before the content it
	// explains rather than after.
	if res.Thinking != "" {
		chunks = append(chunks, frame(map[string]any{"reasoning_content": res.Thinking}, nil))
	}
	return append(chunks,
		frame(map[string]any{"content": res.Text}, nil),
		frame(map[string]any{}, "stop"),
		map[string]any{"Payload": []byte("data: [DONE]\n\n")},
	)
}
