package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

func TestResumePendingRunFeedsToolResultBackToCursor(t *testing.T) {
	clientSide, serverSide := io.Pipe()
	requestReader, requestSide := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	pending := &pendingRun{
		ctx:           ctx,
		cancel:        cancel,
		body:          clientSide,
		writer:        requestSide,
		credentialKey: "credential",
		sessionID:     "session",
		toolCallID:    "call-1",
		exec:          execServerMessage{ID: 7, ExecID: "exec-1", MCPArgs: &mcpArgs{ToolCallID: "call-1"}},
	}

	requestFrames := make(chan []map[string]any, 1)
	go func() {
		var got []map[string]any
		_ = readFrames(requestReader, func(_ byte, payload []byte) bool {
			var message map[string]any
			_ = json.Unmarshal(payload, &message)
			got = append(got, message)
			return len(got) < 2
		})
		requestFrames <- got
	}()
	go func() {
		ended, _ := json.Marshal(update("turnEnded", map[string]any{
			"inputTokens": "12", "outputTokens": "3", "cacheReadTokens": "8", "cacheWriteTokens": "1",
		}))
		_, _ = serverSide.Write(frame(ended))
	}()

	res, err := resumePendingRun(pending, toolResult{ToolCallID: "call-1", Content: json.RawMessage(`"tool output"`)})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if res.Usage.Input != 12 || res.Usage.Output != 3 || res.Usage.CacheRead != 8 || res.Usage.CacheWrite != 1 {
		t.Errorf("usage = %+v", res.Usage)
	}
	frames := <-requestFrames
	if len(frames) != 2 {
		t.Fatalf("request frames = %d", len(frames))
	}
	clientMessage := frames[0]["execClientMessage"].(map[string]any)
	if clientMessage["execId"] != "exec-1" {
		t.Errorf("exec id = %v", clientMessage["execId"])
	}
	mcpResult := clientMessage["mcpResult"].(map[string]any)
	if mcpResult["success"] == nil {
		t.Errorf("mcp result = %+v", mcpResult)
	}
	if frames[1]["execClientControlMessage"] == nil {
		t.Errorf("missing stream close: %+v", frames[1])
	}
}

func TestPendingRunSendsClientHeartbeats(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requestReader, requestWriter := io.Pipe()
	pending := &pendingRun{ctx: ctx, cancel: cancel, writer: requestWriter}
	defer pending.close()
	pending.startHeartbeats(5 * time.Millisecond)

	frames := make(chan map[string]any, 1)
	go func() {
		_ = readFrames(requestReader, func(_ byte, payload []byte) bool {
			var message map[string]any
			_ = json.Unmarshal(payload, &message)
			frames <- message
			return false
		})
	}()
	select {
	case message := <-frames:
		if message["clientHeartbeat"] == nil {
			t.Fatalf("heartbeat frame = %+v", message)
		}
	case <-time.After(time.Second):
		t.Fatal("no client heartbeat")
	}
}

func TestPendingRunStallsOnHeartbeatsOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	clientSide, serverSide := io.Pipe()
	pending := &pendingRun{ctx: ctx, cancel: cancel, body: clientSide}
	defer pending.close()
	go func() {
		for range 10 {
			raw, _ := json.Marshal(update("heartbeat", map[string]any{}))
			if _, err := serverSide.Write(frame(raw)); err != nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	started := time.Now()
	_, _, err := pending.readPhase(20 * time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "no meaningful activity") {
		t.Fatalf("stall error = %v", err)
	}
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("stall took %v", elapsed)
	}
}

func TestPendingRunMeaningfulActivityResetsStall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	clientSide, serverSide := io.Pipe()
	pending := &pendingRun{ctx: ctx, cancel: cancel, body: clientSide}
	defer pending.close()
	go func() {
		time.Sleep(12 * time.Millisecond)
		text, _ := json.Marshal(update("textDelta", map[string]any{"text": "ok"}))
		_, _ = serverSide.Write(frame(text))
		time.Sleep(12 * time.Millisecond)
		ended, _ := json.Marshal(update("turnEnded", map[string]any{"inputTokens": "1"}))
		_, _ = serverSide.Write(frame(ended))
	}()
	res, _, err := pending.readPhase(20 * time.Millisecond)
	if err != nil {
		t.Fatalf("meaningful stream stalled: %v", err)
	}
	if res.Text != "ok" {
		t.Errorf("text = %q", res.Text)
	}
}

func TestPendingRunsAreIsolatedByCredentialAndSession(t *testing.T) {
	closeAllPendingRuns()
	t.Cleanup(closeAllPendingRuns)

	makePending := func(credential, session string) *pendingRun {
		ctx, cancel := context.WithCancel(context.Background())
		return &pendingRun{ctx: ctx, cancel: cancel, credentialKey: credential, sessionID: session}
	}
	first := makePending("credential-a", "session-a")
	second := makePending("credential-a", "session-b")
	third := makePending("credential-b", "session-a")
	for pending, exec := range map[*pendingRun]*execServerMessage{
		first:  {ID: 1, MCPArgs: &mcpArgs{ToolCallID: "same-call", ToolName: "bash"}},
		second: {ID: 2, MCPArgs: &mcpArgs{ToolCallID: "same-call", ToolName: "bash"}},
		third:  {ID: 3, MCPArgs: &mcpArgs{ToolCallID: "same-call", ToolName: "bash"}},
	} {
		if _, err := registerPendingRun(pending, exec); err != nil {
			t.Fatal(err)
		}
	}
	if got := takePendingRun("credential-a", "session-b", "same-call"); got != second {
		t.Fatalf("session-b returned %p; want %p", got, second)
	}
	if got := takePendingRun("credential-b", "session-a", "same-call"); got != third {
		t.Fatalf("credential-b returned %p; want %p", got, third)
	}
	if got := takePendingRun("credential-a", "session-a", "same-call"); got != first {
		t.Fatalf("session-a returned %p; want %p", got, first)
	}
}

func TestPendingRunsInSameSessionUseToolCallID(t *testing.T) {
	closeAllPendingRuns()
	t.Cleanup(closeAllPendingRuns)
	makePending := func() *pendingRun {
		ctx, cancel := context.WithCancel(context.Background())
		return &pendingRun{ctx: ctx, cancel: cancel, credentialKey: "credential", sessionID: "session"}
	}
	first, second := makePending(), makePending()
	if _, err := registerPendingRun(first, &execServerMessage{ID: 1, MCPArgs: &mcpArgs{ToolCallID: "call-a", ToolName: "bash"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := registerPendingRun(second, &execServerMessage{ID: 2, MCPArgs: &mcpArgs{ToolCallID: "call-b", ToolName: "bash"}}); err != nil {
		t.Fatal(err)
	}
	if got := takePendingRun("credential", "session", "call-a"); got != first {
		t.Fatalf("call-a was displaced: got %p want %p", got, first)
	}
	if got := takePendingRun("credential", "session", "call-b"); got != second {
		t.Fatalf("call-b = %p want %p", got, second)
	}
}

func TestPendingRunsWithoutSessionUseToolCallID(t *testing.T) {
	closeAllPendingRuns()
	t.Cleanup(closeAllPendingRuns)
	makePending := func() *pendingRun {
		ctx, cancel := context.WithCancel(context.Background())
		return &pendingRun{ctx: ctx, cancel: cancel, credentialKey: "credential", sessionID: ""}
	}
	first, second := makePending(), makePending()
	if _, err := registerPendingRun(first, &execServerMessage{ID: 1, MCPArgs: &mcpArgs{ToolCallID: "call-a", ToolName: "bash"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := registerPendingRun(second, &execServerMessage{ID: 2, MCPArgs: &mcpArgs{ToolCallID: "call-b", ToolName: "bash"}}); err != nil {
		t.Fatal(err)
	}
	if got := takePendingRun("credential", "", "call-a"); got != first {
		t.Fatalf("call-a was displaced: got %p want %p", got, first)
	}
	if got := takePendingRun("credential", "", "call-b"); got != second {
		t.Fatalf("call-b = %p want %p", got, second)
	}
}

func nextToolContinuation(t *testing.T, parent context.Context) (runResult, *pendingRun, context.CancelFunc) {
	t.Helper()
	closeAllPendingRuns()
	ctx, cancelPending := context.WithCancel(context.Background())
	responseReader, responseWriter := io.Pipe()
	requestReader, requestWriter := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, requestReader) }()
	pending := &pendingRun{
		ctx: ctx, cancel: cancelPending, body: responseReader, writer: requestWriter,
		credentialKey: "account", sessionID: "session",
	}
	call, err := registerPendingRun(pending, &execServerMessage{
		ID: 1, ExecID: "exec-1", MCPArgs: &mcpArgs{ToolCallID: "call-1", ToolName: "bash"},
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		next, _ := json.Marshal(map[string]any{"execServerMessage": map[string]any{
			"id": 2, "execId": "exec-2",
			"mcpArgs": map[string]any{"toolCallId": "call-2", "toolName": "bash", "args": map[string]any{"command": "next"}},
		}})
		_, _ = responseWriter.Write(frame(next))
	}()
	requestParent, cancelParent := context.WithCancel(parent)
	chat := chatRequest{Model: "model", Messages: []chatMessage{{
		Role: "tool", ToolCallID: call.ID, Content: json.RawMessage(`"first result"`),
	}}}
	_, _, res, err := runChat(requestParent, storedAuth{AccessToken: "token", AuthID: "account"}, chat, "model", "session")
	if err != nil {
		cancelParent()
		t.Fatal(err)
	}
	if res.ToolCall == nil || res.ToolCall.ID != "call-2" || res.handoff == nil {
		cancelParent()
		t.Fatalf("second tool result = %+v handoff=%v", res.ToolCall, res.handoff != nil)
	}
	return res, pending, cancelParent
}

func TestSecondToolCallCancellationRemainsAttachedUntilDelivery(t *testing.T) {
	res, pending, cancelParent := nextToolContinuation(t, context.Background())
	defer closeAllPendingRuns()
	cancelParent()
	select {
	case <-pending.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("second tool response detached before delivery")
	}
	if res.handoff == nil {
		t.Fatal("missing second-tool handoff")
	}
}

func TestSecondToolCallDetachesAfterDeliveryCommit(t *testing.T) {
	res, pending, cancelParent := nextToolContinuation(t, context.Background())
	defer closeAllPendingRuns()
	res.commitHandoff()
	cancelParent()
	select {
	case <-pending.ctx.Done():
		t.Fatal("delivered second tool response remained attached to old request")
	case <-time.After(25 * time.Millisecond):
	}
}

func TestToolResultRequestCancellationStopsPendingCursorRun(t *testing.T) {
	closeAllPendingRuns()
	t.Cleanup(closeAllPendingRuns)

	ctx, cancel := context.WithCancel(context.Background())
	responseReader, _ := io.Pipe()
	requestReader, requestWriter := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, requestReader) }()
	pending := &pendingRun{
		ctx: ctx, cancel: cancel, body: responseReader, writer: requestWriter,
		credentialKey: "credential", sessionID: "session",
	}
	call, err := registerPendingRun(pending, &execServerMessage{
		ID: 1, ExecID: "exec", MCPArgs: &mcpArgs{ToolCallID: "call-1", ToolName: "bash"},
	})
	if err != nil {
		t.Fatal(err)
	}
	parent, cancelParent := context.WithCancel(context.Background())
	chat := chatRequest{Model: "model", Messages: []chatMessage{{
		Role: "tool", ToolCallID: call.ID, Content: json.RawMessage(`"result"`),
	}}}
	done := make(chan error, 1)
	go func() {
		_, _, _, err := runChat(parent, storedAuth{AccessToken: "token"}, chat, "model", "session")
		done <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancelParent()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled tool-result continuation succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("tool-result cancellation did not stop Cursor run")
	}
}

func TestCloseAllPendingRunsCancelsStreams(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pending := &pendingRun{ctx: ctx, cancel: cancel, credentialKey: "cred", sessionID: "session", toolCallID: "call"}
	pendingMu.Lock()
	pendingRuns[pendingKey("cred", "session", "call")] = pending
	pendingMu.Unlock()

	closeAllPendingRuns()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("pending context was not cancelled")
	}
	pendingMu.Lock()
	remaining := len(pendingRuns)
	pendingMu.Unlock()
	if remaining != 0 {
		t.Fatalf("pending runs remaining = %d", remaining)
	}
}

func TestCompletionJSONCarriesOpenAIToolCall(t *testing.T) {
	raw := completionJSON("model", "id", runResult{ToolCall: &clientToolCall{
		ID: "call-1", Name: "bash", Arguments: `{"command":"printf ok"}`,
	}})
	var completion struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatal(err)
	}
	if len(completion.Choices) != 1 || completion.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("completion = %s", raw)
	}
	call := completion.Choices[0].Message.ToolCalls[0]
	if call.ID != "call-1" || call.Function.Name != "bash" || call.Function.Arguments != `{"command":"printf ok"}` {
		t.Errorf("call = %+v", call)
	}
}
