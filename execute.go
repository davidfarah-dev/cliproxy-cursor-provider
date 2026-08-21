package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// chatRequest is the subset of the chat-completions body this plugin honours.
type chatRequest struct {
	Model           string        `json:"model"`
	ReasoningEffort string        `json:"reasoning_effort"`
	PromptCacheKey  string        `json:"prompt_cache_key"`
	Messages        []chatMessage `json:"messages"`
	Tools           []chatTool    `json:"tools"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []chatToolCall  `json:"tool_calls"`
}

type chatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// runChat runs one turn for a credential and returns the model name to echo,
// the completion id, and the result.
//
// The reply names the model the client asked for, not the one an alias resolved
// to, so an alias is invisible to the caller.
func runChat(parent context.Context, stored storedAuth, chat chatRequest, requestedModel, sessionID string) (string, string, runResult, error) {
	rememberCredential(stored)

	requested := strings.TrimSpace(requestedModel)
	if requested == "" {
		requested = chat.Model
	}
	sessionID = firstSessionID(sessionID, chat.PromptCacheKey)
	credentialKey := storedCredentialKey(stored)
	if result, ok := lastToolResult(chat.Messages); ok {
		if pending := takePendingRun(credentialKey, sessionID, result.ToolCallID); pending != nil {
			if parent == nil {
				parent = context.Background()
			}
			stop := context.AfterFunc(parent, pending.cancel)
			res, err := resumePendingRun(pending, result)
			if err != nil {
				stop()
				return "", "", runResult{}, err
			}
			if res.ToolCall != nil {
				// A second tool call is another deliberate cross-request handoff.
				// Keep this request's cancellation attached until the handler has
				// successfully delivered that new tool-call response.
				res.handoff = func() { stop() }
			} else {
				stop()
			}
			return requested, "chatcmpl-" + newUUID(), res, nil
		}
		// Another provider may have produced this tool call before CPA fell
		// back to Cursor, or the plugin may have restarted while the client
		// was executing it. Reconstruct the completed exchange as a fresh
		// Cursor prompt rather than rejecting a valid cross-provider turn.
		chat.Messages = append(chat.Messages, chatMessage{
			Role:    "system",
			Content: json.RawMessage(`"The preceding tool call has already completed. Continue from its result; do not repeat that completed call unless the result explicitly requires a retry."`),
		})
	}

	prompt := flattenMessages(chat.Messages)
	if prompt == "" {
		return "", "", runResult{}, errors.New("no prompt content in messages")
	}
	ctx, cancel, detach := requestContextForTurn(parent, snapshot().timeout())
	res, err := clientFor(stored).run(ctx, cancel, credentialKey, requested, chat.ReasoningEffort, prompt, sessionID, chat.Tools)
	if err != nil {
		return "", "", runResult{}, err
	}
	if res.ToolCall != nil {
		// The handler commits this only after the OpenAI tool-call response has
		// been delivered. Until then downstream cancellation still stops Cursor.
		res.handoff = detach
	}
	return requested, "chatcmpl-" + newUUID(), res, nil
}

// flattenMessages collapses an OpenAI message array into a single prompt. The
// agent backend takes one user message per turn rather than a conversation
// array, so a multi-turn exchange is rendered as labelled text.
type toolResult struct {
	ToolCallID string
	Content    json.RawMessage
	IsError    bool
}

func lastToolResult(messages []chatMessage) (toolResult, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		message := messages[i]
		if message.Role != "tool" || strings.TrimSpace(message.ToolCallID) == "" {
			continue
		}
		return toolResult{ToolCallID: cleanToolCallID(message.ToolCallID), Content: message.Content}, true
	}
	return toolResult{}, false
}

func (r toolResult) text() string {
	text := contentText(r.Content)
	if text == "" {
		return "(tool returned no text)"
	}
	return text
}

func storedCredentialKey(stored storedAuth) string {
	if id := strings.TrimSpace(stored.AuthID); id != "" {
		return id
	}
	sum := sha256.Sum256([]byte(stored.AccessToken))
	return hex.EncodeToString(sum[:16])
}

func flattenMessages(messages []chatMessage) string {
	var b strings.Builder
	for _, m := range messages {
		text := contentText(m.Content)
		switch m.Role {
		case "system":
			if text == "" {
				continue
			}
			if b.Len() == 0 {
				b.WriteString(text)
			} else {
				b.WriteString("\n\nSystem: ")
				b.WriteString(text)
			}
		case "user":
			if text == "" {
				continue
			}
			b.WriteString("\n\nUser: ")
			b.WriteString(text)
		case "assistant":
			if text != "" {
				b.WriteString("\n\nAssistant: ")
				b.WriteString(text)
			}
			for _, call := range m.ToolCalls {
				name := strings.TrimSpace(call.Function.Name)
				if name == "" {
					name = "unnamed"
				}
				b.WriteString("\n\nAssistant requested tool ")
				b.WriteString(name)
				if id := strings.TrimSpace(call.ID); id != "" {
					b.WriteString(" (call ")
					b.WriteString(id)
					b.WriteByte(')')
				}
				if arguments := strings.TrimSpace(call.Function.Arguments); arguments != "" {
					b.WriteString(" with arguments: ")
					b.WriteString(arguments)
				}
			}
		case "tool":
			if text == "" {
				text = "(tool returned no text)"
			}
			b.WriteString("\n\nTool result")
			if name := strings.TrimSpace(m.Name); name != "" {
				b.WriteString(" from ")
				b.WriteString(name)
			}
			if id := strings.TrimSpace(m.ToolCallID); id != "" {
				b.WriteString(" (call ")
				b.WriteString(id)
				b.WriteByte(')')
			}
			b.WriteString(": ")
			b.WriteString(text)
		default:
			if text == "" {
				continue
			}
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
	finishReason := "stop"
	if res.Thinking != "" {
		message["reasoning_content"] = res.Thinking
	}
	if res.ToolCall != nil {
		finishReason = "tool_calls"
		message["tool_calls"] = []map[string]any{{
			"id":   res.ToolCall.ID,
			"type": "function",
			"function": map[string]any{
				"name":      res.ToolCall.Name,
				"arguments": res.ToolCall.Arguments,
			},
		}}
	}

	raw, _ := json.Marshal(map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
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
	if res.ToolCall != nil {
		frames = append(frames,
			delta(map[string]any{"tool_calls": []map[string]any{{
				"index": 0,
				"id":    res.ToolCall.ID,
				"type":  "function",
				"function": map[string]any{
					"name":      res.ToolCall.Name,
					"arguments": res.ToolCall.Arguments,
				},
			}}}, nil),
			delta(map[string]any{}, "tool_calls"),
		)
	} else {
		frames = append(frames,
			delta(map[string]any{"content": res.Text}, nil),
			delta(map[string]any{}, "stop"),
		)
	}
	frames = append(frames,
		// A usage frame, the way include_usage renders one. Without it the
		// gateway records the request with no tokens against it.
		frame(map[string]any{"choices": []map[string]any{}, "usage": usageBlock(res.Usage)}),
		[]byte("data: [DONE]\n\n"),
	)
	return frames
}
