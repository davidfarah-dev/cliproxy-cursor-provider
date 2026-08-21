package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// pendingRun holds one live Cursor bidi stream while the OpenAI client executes
// the tool Cursor requested. The next chat-completions turn consumes it.
type pendingRun struct {
	ctx           context.Context
	cancel        context.CancelFunc
	body          io.ReadCloser
	writer        *io.PipeWriter
	credentialKey string
	sessionID     string
	toolCallID    string
	exec          execServerMessage
	once          sync.Once
}

func (p *pendingRun) close() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		if p.writer != nil {
			_ = p.writer.Close()
		}
		if p.body != nil {
			_ = p.body.Close()
		}
		if p.cancel != nil {
			p.cancel()
		}
	})
}

var (
	pendingMu   sync.Mutex
	pendingRuns = map[string]*pendingRun{}
)

func pendingKey(credentialKey, sessionID, toolCallID string) string {
	return strings.Join([]string{credentialKey, cleanSessionID(sessionID), cleanToolCallID(toolCallID)}, "\x00")
}

func registerPendingRun(pending *pendingRun, exec *execServerMessage) (*clientToolCall, error) {
	if pending == nil || exec == nil {
		return nil, errors.New("Cursor tool request had no live run")
	}
	call, err := clientCallFromExec(exec)
	if err != nil {
		return nil, err
	}
	pending.exec = *exec
	pending.toolCallID = call.ID
	key := pendingKey(pending.credentialKey, pending.sessionID, call.ID)

	pendingMu.Lock()
	old := pendingRuns[key]
	var stale []*pendingRun
	for existingKey, existing := range pendingRuns {
		if existing == pending || existing.credentialKey != pending.credentialKey || existing.sessionID != pending.sessionID {
			continue
		}
		delete(pendingRuns, existingKey)
		stale = append(stale, existing)
	}
	pendingRuns[key] = pending
	pendingMu.Unlock()
	if old != nil && old != pending {
		stale = append(stale, old)
	}
	for _, existing := range stale {
		existing.close()
	}
	go func() {
		<-pending.ctx.Done()
		pendingMu.Lock()
		if pendingRuns[key] == pending {
			delete(pendingRuns, key)
		}
		pendingMu.Unlock()
		pending.close()
	}()
	return call, nil
}

func closeAllPendingRuns() {
	pendingMu.Lock()
	all := make([]*pendingRun, 0, len(pendingRuns))
	for key, pending := range pendingRuns {
		delete(pendingRuns, key)
		all = append(all, pending)
	}
	pendingMu.Unlock()
	for _, pending := range all {
		pending.close()
	}
}

func takePendingRun(credentialKey, sessionID, toolCallID string) *pendingRun {
	key := pendingKey(credentialKey, sessionID, toolCallID)
	pendingMu.Lock()
	pending := pendingRuns[key]
	delete(pendingRuns, key)
	pendingMu.Unlock()
	return pending
}

func resumePendingRun(pending *pendingRun, result toolResult) (runResult, error) {
	var empty runResult
	if pending == nil {
		return empty, errors.New("Cursor tool result has no pending turn to resume")
	}
	fail := func(err error) (runResult, error) {
		pending.close()
		return empty, err
	}
	if result.ToolCallID != pending.toolCallID {
		return fail(fmt.Errorf("Cursor tool result id %q does not match pending id %q", result.ToolCallID, pending.toolCallID))
	}
	if err := sendToolResult(pending, result); err != nil {
		return fail(err)
	}

	for {
		res, exec, err := readCursorPhase(pending.body)
		if err != nil {
			pending.close()
			return res, err
		}
		if exec == nil {
			pending.close()
			return res, nil
		}
		if exec.MCPArgs != nil && cleanToolCallID(exec.MCPArgs.ToolCallID) == result.ToolCallID {
			// Cursor can retry the same execution message before it observes the
			// result. Re-send the idempotent client result and keep waiting.
			pending.exec = *exec
			if err := sendToolResult(pending, result); err != nil {
				return fail(err)
			}
			continue
		}
		call, errCall := registerPendingRun(pending, exec)
		if errCall != nil {
			return fail(errCall)
		}
		res.ToolCall = call
		return res, nil
	}
}

func sendToolResult(pending *pendingRun, result toolResult) error {
	text := result.text()
	message := map[string]any{
		"execClientMessage": map[string]any{
			"id":     pending.exec.ID,
			"execId": pending.exec.ExecID,
			"mcpResult": map[string]any{
				"success": map[string]any{
					"content": []any{map[string]any{"text": map[string]any{"text": text}}},
					"isError": result.IsError,
				},
			},
		},
	}
	if result.IsError {
		message = map[string]any{
			"execClientMessage": map[string]any{
				"id":     pending.exec.ID,
				"execId": pending.exec.ExecID,
				"mcpResult": map[string]any{
					"error": map[string]any{"error": text},
				},
			},
		}
	}
	if err := writePendingFrame(pending.writer, message); err != nil {
		return err
	}
	return writePendingFrame(pending.writer, map[string]any{
		"execClientControlMessage": map[string]any{
			"streamClose": map[string]any{"id": pending.exec.ID},
		},
	})
}

func writePendingFrame(writer *io.PipeWriter, message any) error {
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	_, err = writer.Write(frame(raw))
	return err
}
