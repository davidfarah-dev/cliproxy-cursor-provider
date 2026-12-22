package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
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
	mcpTools      []map[string]any
	exec          execServerMessage
	writeMu       sync.Mutex
	once          sync.Once
}

const (
	cursorHeartbeatInterval = 5 * time.Second
	cursorStallTimeout      = 30 * time.Second
)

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
	pendingRuns[key] = pending
	pendingMu.Unlock()
	// Only an exact credential/session/tool-call collision is stale. Evicting
	// every call in a session breaks parallel tools and all sessionless clients,
	// whose independent calls intentionally share the empty session bucket.
	if old != nil && old != pending {
		old.close()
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

func cancelPendingRun(credentialKey, sessionID, toolCallID string) {
	if pending := takePendingRun(credentialKey, sessionID, toolCallID); pending != nil {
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

func (p *pendingRun) startHeartbeats(interval time.Duration) {
	if p == nil || interval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				if err := p.writeMessage(map[string]any{"clientHeartbeat": map[string]any{}}); err != nil {
					p.cancel()
					return
				}
			}
		}
	}()
}

func (p *pendingRun) readPhase(timeout time.Duration) (runResult, *execServerMessage, error) {
	var empty runResult
	if p == nil || p.body == nil {
		return empty, nil, errors.New("Cursor run has no response stream")
	}
	if timeout <= 0 {
		return p.readServerPhase(nil)
	}
	touch := make(chan struct{}, 1)
	stop := make(chan struct{})
	fired := make(chan struct{})
	go func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			select {
			case <-touch:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(timeout)
			case <-timer.C:
				close(fired)
				_ = p.body.Close()
				return
			case <-stop:
				return
			case <-p.ctx.Done():
				return
			}
		}
	}()
	res, exec, err := p.readServerPhase(func(meaningful bool) {
		if !meaningful {
			return
		}
		select {
		case touch <- struct{}{}:
		default:
		}
	})
	close(stop)
	select {
	case <-fired:
		return res, exec, fmt.Errorf("Cursor stream produced no meaningful activity for %s", timeout)
	default:
		return res, exec, err
	}
}

// Tool discovery is an upstream control exchange, not a downstream tool call.
// Keep reading the same phase after replying so text, thinking and usage survive.
func (p *pendingRun) readServerPhase(activity func(bool)) (runResult, *execServerMessage, error) {
	var result runResult
	rejected := 0
	for {
		phase, exec, err := readCursorPhase(p.body, activity)
		result.Text += phase.Text
		result.Thinking += phase.Thinking
		result.Usage = phase.Usage
		if err != nil || exec == nil || exec.MCPArgs != nil {
			return result, exec, err
		}
		if exec.MCPStateExecArgs != nil {
			if err := p.sendMCPState(exec); err != nil {
				return result, nil, err
			}
			continue
		}
		rejected++
		if rejected > 4 {
			return result, nil, fmt.Errorf("Cursor repeatedly requested unavailable native tools: %s", exec.NativeKind)
		}
		if err := p.rejectNativeTool(exec); err != nil {
			return result, nil, err
		}
	}
}

func (p *pendingRun) sendMCPState(exec *execServerMessage) error {
	servers := []any{}
	if len(p.mcpTools) > 0 {
		servers = append(servers, map[string]any{
			"serverName": "openai", "serverIdentifier": "openai", "tools": p.mcpTools,
		})
	}
	if err := p.writeMessage(map[string]any{"execClientMessage": map[string]any{
		"id": exec.ID, "execId": exec.ExecID,
		"mcpStateExecResult": map[string]any{"success": map[string]any{"servers": servers}},
	}}); err != nil {
		return err
	}
	return p.writeMessage(map[string]any{"execClientControlMessage": map[string]any{
		"streamClose": map[string]any{"id": exec.ID},
	}})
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
		res, exec, err := pending.readPhase(cursorStallTimeout)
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
	if err := pending.writeMessage(message); err != nil {
		return err
	}
	return pending.writeMessage(map[string]any{
		"execClientControlMessage": map[string]any{
			"streamClose": map[string]any{"id": pending.exec.ID},
		},
	})
}

func (p *pendingRun) writeMessage(message any) error {
	if p == nil || p.writer == nil {
		return errors.New("Cursor run has no writable request stream")
	}
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err = p.writer.Write(frame(raw))
	return err
}
