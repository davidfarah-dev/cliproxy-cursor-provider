package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
	server := httptest.NewServer(handler)
	c := newCursorClient("test-token", "machine", "mac", 10*time.Second)
	c.agentBase = server.URL
	c.accountBase = server.URL
	// Pre-seed the catalog so run() does not need a model lookup round trip.
	c.cached = []cursorModel{{ModelID: "test-model", DisplayModelID: "test-model", DisplayName: "Test"}}
	return c, server.Close
}

func update(kind string, body map[string]any) map[string]any {
	return map[string]any{"interactionUpdate": map[string]any{kind: body}}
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

	res, err := c.run(context.Background(), "test-model", "hi")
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

// The defect this guards: the server asks the client to run a tool, this
// gateway never answers, and the turn never closes. Returning the partial text
// as a success hands the caller a sentence that stops mid-thought and a token
// count of zero, indistinguishable from a genuinely short reply.
func TestRunRefusesATurnThatNeverEnded(t *testing.T) {
	c, done := testClient(t, connectStream(t,
		update("textDelta", map[string]any{"text": "I will verify with a quick"}),
		update("toolCallStarted", map[string]any{"toolName": "run_terminal_cmd"}),
	))
	defer done()

	res, err := c.run(context.Background(), "test-model", "hi")
	if err == nil {
		t.Fatalf("run returned a partial answer as success: %q", res.Text)
	}
	for _, want := range []string{"run_terminal_cmd", "does not run tools"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %v", want, err)
		}
	}
}

// A stream that simply stops, with no tool involved, is still a failed turn.
func TestRunRefusesATruncatedStream(t *testing.T) {
	c, done := testClient(t, connectStream(t,
		update("textDelta", map[string]any{"text": "half an ans"}),
	))
	defer done()

	if _, err := c.run(context.Background(), "test-model", "hi"); err == nil {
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

	_, err := c.run(context.Background(), "test-model", "hi")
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

	res, err := c.run(context.Background(), "test-model", "hi")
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

	if _, err := c.run(context.Background(), "test-model", "hi"); err != nil {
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

	if _, err := c.run(context.Background(), "test-model", "hi"); err != nil {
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

	_, err := c.run(context.Background(), "test-model", "hi")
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
