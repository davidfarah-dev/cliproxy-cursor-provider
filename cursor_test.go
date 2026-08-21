package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// connectStream writes JSON objects as Connect frames, the way the backend does.
func connectStream(t *testing.T, updates ...map[string]any) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		for _, u := range updates {
			raw, err := json.Marshal(u)
			if err != nil {
				t.Errorf("marshal frame: %v", err)
				return
			}
			if _, err := w.Write(frame(raw)); err != nil {
				return
			}
		}
	}
}

func testClient(t *testing.T, handler http.Handler) (*cursorClient, func()) {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = true
	server.StartTLS()
	c := newCursorClient("test-token", "machine", "mac", 10*time.Second)
	c.http = server.Client()
	c.http.Timeout = 10 * time.Second
	c.agentBase = server.URL
	c.accountBase = server.URL
	// Pre-seed the catalog so run() does not need a model lookup round trip.
	c.cached = []cursorModel{{ModelID: "test-model", DisplayModelID: "test-model", DisplayName: "Test"}}
	return c, server.Close
}

func update(kind string, body map[string]any) map[string]any {
	return map[string]any{"interactionUpdate": map[string]any{kind: body}}
}

func testRun(c *cursorClient, prompt, sessionID string, tools []chatTool) (runResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	return c.run(ctx, cancel, "test-credential", "test-model", "", prompt, sessionID, tools)
}

func TestRunRejectsFableToolsBeforeNetwork(t *testing.T) {
	called := false
	c, done := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		http.Error(w, "must not be called", http.StatusInternalServerError)
	}))
	defer done()
	c.cached = []cursorModel{{ModelID: "claude-fable-5-thinking-high", DisplayModelID: "claude-fable-5-thinking-high"}}
	var tools []chatTool
	if err := json.Unmarshal([]byte(`[{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}]`), &tools); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	_, err := c.run(ctx, cancel, "credential", "claude-fable-5-thinking-high", "", "hi", "session", tools)
	if err == nil || !strings.Contains(err.Error(), "does not support client-executed tools") {
		t.Fatalf("error = %v", err)
	}
	if called {
		t.Fatal("Fable tool request reached Cursor network")
	}
}

func TestFableToolSupportIsRejectedWithoutHidingText(t *testing.T) {
	if cursorModelSupportsClientTools("claude-fable-5-thinking-high") {
		t.Fatal("Fable tool support was advertised despite live all-variant stalls")
	}
	if !cursorModelSupportsClientTools("claude-opus-5-thinking-high") || !cursorModelSupportsClientTools("composer-2.5") {
		t.Fatal("supported model was rejected")
	}
}

func TestCleanToolCallIDPreservesDistinctPunctuation(t *testing.T) {
	colon := cleanToolCallID("call:a")
	slash := cleanToolCallID("call/a")
	if colon == slash {
		t.Fatalf("distinct raw ids collided: %q", colon)
	}
	if colon == "call_a" || slash == "call_a" {
		t.Fatalf("changed id lacks collision-resistant suffix: colon=%q slash=%q", colon, slash)
	}
	if got := cleanToolCallID("safe_call-1"); got != "safe_call-1" {
		t.Errorf("safe id changed: %q", got)
	}
	if len(colon) > 120 || len(slash) > 120 {
		t.Errorf("cleaned id too long: %d/%d", len(colon), len(slash))
	}
}

// A completed turn yields its text, its reasoning and the backend's counts.
func TestRunAssemblesACompletedTurn(t *testing.T) {
	c, done := testClient(t, connectStream(t,
		update("thinkingDelta", map[string]any{"text": "first "}),
		update("thinkingDelta", map[string]any{"text": "thought"}),
		update("textDelta", map[string]any{"text": "hello "}),
		update("textDelta", map[string]any{"text": "world"}),
		update("turnEnded", map[string]any{
			"inputTokens": "11", "outputTokens": "5", "reasoningTokens": "3",
			"cacheReadTokens": "7", "cacheWriteTokens": "2",
		}),
	))
	defer done()

	res, err := testRun(c, "hi", "", nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Text != "hello world" {
		t.Errorf("text = %q", res.Text)
	}
	if res.Thinking != "first thought" {
		t.Errorf("thinking = %q", res.Thinking)
	}
	want := tokenUsage{Input: 11, Output: 5, Reasoning: 3, CacheRead: 7, CacheWrite: 2}
	if res.Usage != want {
		t.Errorf("usage = %+v; want %+v", res.Usage, want)
	}
}

// Cursor tool requests are returned to the OpenAI client immediately, while the
// live bidi stream stays parked for the following tool-result turn.
func TestRunReturnsAToolCallImmediately(t *testing.T) {
	toolSeen := make(chan struct{})
	unblock := make(chan struct{})
	c, done := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		for _, u := range []map[string]any{
			update("toolCallStarted", map[string]any{
				"callId": "call-1",
				"toolCall": map[string]any{"mcpToolCall": map[string]any{"args": map[string]any{
					"toolCallId": "call-1", "toolName": "bash", "args": map[string]any{"command": "printf ok"},
				}}},
			}),
			{"execServerMessage": map[string]any{
				"id": 7, "execId": "exec-1",
				"mcpArgs": map[string]any{"toolCallId": "call-1", "toolName": "bash", "args": map[string]any{"command": "printf ok"}},
			}},
		} {
			raw, _ := json.Marshal(u)
			_, _ = w.Write(frame(raw))
		}
		close(toolSeen)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-unblock
	}))
	defer func() { close(unblock); done() }()

	started := time.Now()
	res, err := testRun(c, "hi", "tool-session", nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("tool request took %v", elapsed)
	}
	<-toolSeen
	if res.ToolCall == nil {
		t.Fatal("no tool call returned")
	}
	if res.ToolCall.Name != "bash" || res.ToolCall.Arguments != `{"command":"printf ok"}` {
		t.Errorf("tool call = %+v", res.ToolCall)
	}
}

func TestRunCarriesStableConversationIdentityAndClientTools(t *testing.T) {
	var got struct {
		RunRequest struct {
			ConversationID string `json:"conversationId"`
			AgentSessionID string `json:"agentSessionId"`
			Harness        string `json:"harness"`
			MCPTools       struct {
				Tools []struct {
					Name               string         `json:"name"`
					ProviderIdentifier string         `json:"providerIdentifier"`
					ToolName           string         `json:"toolName"`
					InputSchema        map[string]any `json:"inputSchema"`
				} `json:"mcpTools"`
			} `json:"mcpTools"`
		} `json:"runRequest"`
	}
	c, done := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var decodeErr error
		decodeDone := make(chan struct{})
		go func() {
			defer close(decodeDone)
			var header [5]byte
			if _, decodeErr = io.ReadFull(r.Body, header[:]); decodeErr != nil {
				return
			}
			payload := make([]byte, binary.BigEndian.Uint32(header[1:]))
			if _, decodeErr = io.ReadFull(r.Body, payload); decodeErr != nil {
				return
			}
			decodeErr = json.Unmarshal(payload, &got)
		}()
		w.Header().Set("Content-Type", "application/connect+json")
		ended, _ := json.Marshal(update("turnEnded", map[string]any{"inputTokens": "1"}))
		_, _ = w.Write(frame(ended))
		<-decodeDone
		if decodeErr != nil {
			t.Errorf("decode run request: %v", decodeErr)
		}
	}))
	defer done()

	var tools []chatTool
	if err := json.Unmarshal([]byte(`[{"type":"function","function":{"name":"bash","description":"run a command","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}}]`), &tools); err != nil {
		t.Fatalf("decode tools: %v", err)
	}
	if _, err := testRun(c, "hi", "opaque-session", tools); err != nil {
		t.Fatalf("run: %v", err)
	}
	wantID := cursorConversationID("opaque-session")
	if got.RunRequest.ConversationID != wantID || got.RunRequest.AgentSessionID != wantID {
		t.Errorf("conversation ids = %q/%q; want %q", got.RunRequest.ConversationID, got.RunRequest.AgentSessionID, wantID)
	}
	if got.RunRequest.Harness != "pi" {
		t.Errorf("harness = %q; want pi", got.RunRequest.Harness)
	}
	if len(got.RunRequest.MCPTools.Tools) != 1 {
		t.Fatalf("mcp tools = %+v", got.RunRequest.MCPTools.Tools)
	}
	tool := got.RunRequest.MCPTools.Tools[0]
	if tool.Name != "openai-bash" || tool.ProviderIdentifier != "openai" || tool.ToolName != "bash" {
		t.Errorf("tool mapping = %+v", tool)
	}
	if tool.InputSchema["type"] != "object" {
		t.Errorf("tool schema = %+v", tool.InputSchema)
	}
}

// A stream that simply stops, with no tool involved, is still a failed turn.
func TestRunRefusesATruncatedStream(t *testing.T) {
	c, done := testClient(t, connectStream(t,
		update("textDelta", map[string]any{"text": "half an ans"}),
	))
	defer done()

	if _, err := testRun(c, "hi", "", nil); err == nil {
		t.Fatal("a stream that ended mid-answer was reported as success")
	} else if !strings.Contains(err.Error(), "without closing the turn") {
		t.Errorf("unexpected error: %v", err)
	}
}

// An error frame must surface, not be swallowed into an empty answer.
func TestRunSurfacesAnErrorFrame(t *testing.T) {
	c, done := testClient(t, connectStream(t,
		map[string]any{"error": map[string]any{"code": "unauthenticated", "message": "bad token"}},
	))
	defer done()

	_, err := testRun(c, "hi", "", nil)
	if err == nil {
		t.Fatal("an error frame was swallowed")
	}
	if !strings.Contains(err.Error(), "unauthenticated") {
		t.Errorf("error does not carry the server's code: %v", err)
	}
}

// Frames this build does not understand must not break a turn, or every new
// server message becomes an outage.
func TestRunIgnoresUnknownFrames(t *testing.T) {
	c, done := testClient(t, connectStream(t,
		map[string]any{"someFutureEnvelope": map[string]any{"x": 1}},
		update("brandNewUpdate", map[string]any{"y": 2}),
		update("textDelta", map[string]any{"text": "ok"}),
		update("turnEnded", map[string]any{"inputTokens": "1", "outputTokens": "1"}),
	))
	defer done()

	res, err := testRun(c, "hi", "", nil)
	if err != nil {
		t.Fatalf("an unknown frame broke the turn: %v", err)
	}
	if res.Text != "ok" {
		t.Errorf("text = %q", res.Text)
	}
}

// Every request must carry the headers the backend gates on, and the checksum
// must be the shape it expects.
func TestRequestHeaders(t *testing.T) {
	var got http.Header
	c, done := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/connect+json")
		raw, _ := json.Marshal(update("turnEnded", map[string]any{"inputTokens": "1"}))
		_, _ = w.Write(frame(raw))
	}))
	defer done()

	if _, err := testRun(c, "hi", "stable-session", nil); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got.Get("authorization") != "bearer test-token" {
		t.Errorf("authorization = %q", got.Get("authorization"))
	}
	if got.Get("connect-protocol-version") != "1" {
		t.Errorf("missing connect-protocol-version")
	}
	if got.Get("x-cursor-client-version") == "" {
		t.Errorf("missing x-cursor-client-version")
	}
	if want := cursorConversationID("stable-session"); got.Get("x-session-id") != want {
		t.Errorf("x-session-id = %q; want stable session %q", got.Get("x-session-id"), want)
	}

	// <unpadded base64url of 6 bytes = 8 chars><machineId>/<macMachineId>
	sum := got.Get("x-cursor-checksum")
	prefix, rest, ok := strings.Cut(sum, "machine")
	if !ok || rest != "/mac" {
		t.Fatalf("checksum shape = %q", sum)
	}
	if len(prefix) != 8 {
		t.Errorf("checksum prefix = %q; want 8 chars for 6 bytes unpadded", prefix)
	}
	if _, err := base64.RawURLEncoding.DecodeString(prefix); err != nil {
		t.Errorf("checksum prefix is not unpadded base64url: %v", err)
	}
	if strings.ContainsAny(prefix, "+/=") {
		t.Errorf("checksum prefix uses standard base64 alphabet or padding: %q", prefix)
	}
}

// The credential must never ride in a URL, where it lands in access logs.
func TestTokenIsNotInTheURL(t *testing.T) {
	var gotURL string
	c, done := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.String()
		w.Header().Set("Content-Type", "application/connect+json")
		raw, _ := json.Marshal(update("turnEnded", map[string]any{"inputTokens": "1"}))
		_, _ = w.Write(frame(raw))
	}))
	defer done()

	if _, err := testRun(c, "hi", "", nil); err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.Contains(gotURL, "test-token") {
		t.Errorf("the access token appeared in the request URL: %s", gotURL)
	}
}

// An upstream failure must name the status, and must not paste the credential
// into the error text that gets logged and returned to a client.
func TestUpstreamErrorDoesNotLeakTheToken(t *testing.T) {
	c, done := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"nope"}`))
	}))
	defer done()

	_, err := testRun(c, "hi", "", nil)
	if err == nil {
		t.Fatal("an HTTP 401 was reported as success")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("error does not name the status: %v", err)
	}
	if strings.Contains(err.Error(), "test-token") {
		t.Errorf("the access token leaked into an error: %v", err)
	}
}

// TestAllowanceReadsThePlanAndThePeriod pins the two reads that make the
// subscription's included usage visible, against payloads captured verbatim
// from a live Ultra account.
func TestAllowanceReadsThePlanAndThePeriod(t *testing.T) {
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/aiserver.v1.DashboardService/GetPlanInfo":
			_, _ = w.Write([]byte(`{"planInfo":{"planName":"Ultra","includedAmountCents":40000,` +
				`"price":"$200/mo","billingCycleEnd":"1789830899000","planOwner":"PLAN_OWNER_STRIPE"}}`))
		case "/aiserver.v1.DashboardService/GetCurrentPeriodUsage":
			_, _ = w.Write([]byte(`{"billingCycleStart":"1787152499000","billingCycleEnd":"1789830899000",` +
				`"planUsage":{"totalSpend":132,"includedSpend":132,"remaining":39868,"limit":40000}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := newCursorClient("token", "m", "mm", 10*time.Second)
	client.accountBase = server.URL

	allowance, err := client.allowance(context.Background())
	if err != nil {
		t.Fatalf("allowance: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("expected both reads, saw %v", seen)
	}
	if allowance.PlanName != "Ultra" || allowance.Price != "$200/mo" {
		t.Errorf("plan = %q %q", allowance.PlanName, allowance.Price)
	}
	if allowance.LimitCents != 40000 || allowance.UsedCents != 132 {
		t.Errorf("limit/used = %v %v", allowance.LimitCents, allowance.UsedCents)
	}
	if allowance.Remaining() != 39868 {
		t.Errorf("remaining = %v", allowance.Remaining())
	}
	if got := allowance.CycleEnd.UnixMilli(); got != 1789830899000 {
		t.Errorf("cycle end = %d", got)
	}
}

// TestAllowanceWithoutAPeriodLimitFallsBackToThePlan proves the period's limit
// is preferred but its absence is not fatal: what was bought still bounds the
// meter.
func TestAllowanceWithoutAPeriodLimitFallsBackToThePlan(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/aiserver.v1.DashboardService/GetPlanInfo" {
			_, _ = w.Write([]byte(`{"planInfo":{"planName":"Pro","includedAmountCents":2000}}`))
			return
		}
		_, _ = w.Write([]byte(`{"planUsage":{"totalSpend":500}}`))
	}))
	defer server.Close()

	client := newCursorClient("token", "m", "mm", 10*time.Second)
	client.accountBase = server.URL

	allowance, err := client.allowance(context.Background())
	if err != nil {
		t.Fatalf("allowance: %v", err)
	}
	if allowance.LimitCents != 2000 {
		t.Errorf("limit = %v, want the plan's 2000", allowance.LimitCents)
	}
	if got := allowance.UsedPercent(); got != 25 {
		t.Errorf("used percent = %v, want 25", got)
	}
	// No timestamp anywhere, so the page must not claim a reset date.
	if !allowance.CycleEnd.IsZero() {
		t.Errorf("cycle end = %v, want the zero time", allowance.CycleEnd)
	}
}

// TestAllowanceWithNoLimitReportsNoPercentage guards the division: an account
// Cursor reports no allowance for must not render as 100% used.
func TestAllowanceWithNoLimitReportsNoPercentage(t *testing.T) {
	if got := (planAllowance{UsedCents: 10}).UsedPercent(); got != -1 {
		t.Errorf("used percent = %v, want -1", got)
	}
	if got := (planAllowance{LimitCents: 100, UsedCents: 250}).Remaining(); got != 0 {
		t.Errorf("remaining = %v, want 0", got)
	}
}
