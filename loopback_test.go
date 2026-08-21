package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// The endpoint speaks for a paid account. Anything that reaches it without the
// key this plugin minted must be turned away before a credential is resolved.
func TestLoopbackRefusesAKeyItDidNotMint(t *testing.T) {
	endpoint, err := loopbackEndpoint()
	if err != nil {
		t.Fatalf("loopback endpoint: %v", err)
	}
	client := &http.Client{Timeout: 10 * time.Second}

	for name, key := range map[string]string{
		"no key at all":      "",
		"no account half":    endpoint.secret,
		"a forged secret":    strings.Repeat("a", len(endpoint.secret)) + ".lab",
		"a truncated key":    endpoint.secret[:len(endpoint.secret)-1] + ".lab",
		"an empty secret":    ".lab",
		"someone else's key": "0123456789abcdef.lab",
	} {
		t.Run(name, func(t *testing.T) {
			req, errReq := http.NewRequest(http.MethodPost, endpoint.baseURL()+"/chat/completions",
				strings.NewReader(`{"model":"composer-2.5","messages":[{"role":"user","content":"hi"}]}`))
			if errReq != nil {
				t.Fatalf("build request: %v", errReq)
			}
			if key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
			resp, errDo := client.Do(req)
			if errDo != nil {
				t.Fatalf("request: %v", errDo)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("status = %d; want 401 for %s", resp.StatusCode, name)
			}
		})
	}
}

// The account half of the key is how a request that arrives here says which
// signed-in account the scheduler picked, so it has to survive the round trip
// intact, including ids that carry the separator this key format uses.
func TestLoopbackAcceptsStableSessionHeaders(t *testing.T) {
	for name, want := range map[string]string{
		"X-Session-Affinity":  "affinity-session",
		"X-Session-ID":        "session-id",
		"X-Client-Request-Id": "request-id",
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.Header.Set(name, want)
			if got := requestSessionID(req); got != want {
				t.Errorf("requestSessionID() = %q; want %q", got, want)
			}
		})
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("X-Session-Affinity", "bad\nsession")
	if got := requestSessionID(req); got != "" {
		t.Errorf("control-bearing session was accepted: %q", got)
	}
}

func TestLoopbackShutdownStopsListenerAndAllowsFreshEndpoint(t *testing.T) {
	endpoint, err := loopbackEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	oldAddr := endpoint.addr
	if err := shutdownLoopback(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	conn, err := net.DialTimeout("tcp", oldAddr, 100*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Fatalf("old loopback %s still accepts connections", oldAddr)
	}
	fresh, err := loopbackEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	if fresh == endpoint || fresh.addr == oldAddr {
		t.Fatalf("fresh endpoint reused shutdown instance/address: old=%p %s new=%p %s", endpoint, oldAddr, fresh, fresh.addr)
	}
}

func TestMethodShutdownUsesLoopbackLifecycle(t *testing.T) {
	endpoint, err := loopbackEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	raw := handleMethod(pluginabi.MethodPluginShutdown, nil)
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
		t.Fatalf("shutdown response = %s, err=%v", raw, err)
	}
	conn, err := net.DialTimeout("tcp", endpoint.addr, 100*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Fatal("method shutdown left the listener accepting connections")
	}
}

func TestLoopbackShutdownDrainsInflightHandler(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	endpoint, err := startLoopbackServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "ok")
	}))
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = http.Get("http://" + endpoint.addr + "/inflight")
	}()
	<-started
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- endpoint.shutdown() }()
	select {
	case err := <-shutdownDone:
		t.Fatalf("shutdown returned before handler drained: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	if err := <-shutdownDone; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	<-done
}

func TestLoopbackCancellationCancelsCursorRequest(t *testing.T) {
	clearCursorClients()
	clearKnownCredentials()
	t.Cleanup(clearCursorClients)
	t.Cleanup(clearKnownCredentials)

	upstreamStarted := make(chan struct{})
	upstreamCancelled := make(chan struct{})
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(upstreamStarted)
		<-r.Context().Done()
		close(upstreamCancelled)
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	stored := storedAuth{AccessToken: "cancel-token", AuthID: "cancel-account", MachineID: "machine", MacMachineID: "mac"}
	client := newCursorClient(stored.AccessToken, stored.MachineID, stored.MacMachineID, time.Minute)
	client.http = upstream.Client()
	client.http.Timeout = time.Minute
	client.agentBase = upstream.URL
	client.cached = []cursorModel{{ModelID: "test-model", DisplayModelID: "test-model"}}
	clientMu.Lock()
	clientPool[cursorClientKey(stored, snapshot().timeout())] = client
	clientMu.Unlock()
	rememberCredential(stored)

	endpoint := &loopback{secret: "test-secret"}
	downstream := httptest.NewServer(http.HandlerFunc(endpoint.serveChat))
	defer downstream.Close()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, downstream.URL,
		strings.NewReader(`{"model":"test-model","messages":[{"role":"user","content":"wait"}]}`))
	req.Header.Set("Authorization", "Bearer "+endpoint.keyFor(stored.AuthID))
	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	<-upstreamStarted
	cancel()
	select {
	case <-upstreamCancelled:
	case <-time.After(time.Second):
		t.Fatal("downstream cancellation did not cancel Cursor request")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("downstream handler did not return after cancellation")
	}
}

func TestLoopbackKeyNamesTheAccount(t *testing.T) {
	endpoint, err := loopbackEndpoint()
	if err != nil {
		t.Fatalf("loopback endpoint: %v", err)
	}
	for _, authID := range []string{"lab", "user@example.com", "id.with.dots", "0"} {
		got, ok := endpoint.authIDFromKey(endpoint.keyFor(authID))
		if !ok {
			t.Fatalf("key for %q was rejected by its own endpoint", authID)
		}
		if got != authID {
			t.Errorf("round trip of %q gave %q", authID, got)
		}
	}
	// An unnamed account is the config credential, filed under the same key
	// rememberCredential uses for it.
	if got, _ := endpoint.authIDFromKey(endpoint.keyFor("")); got != configuredAuthID {
		t.Errorf("empty auth id resolved to %q; want %q", got, configuredAuthID)
	}
}

// A streamed request is accounted for from a usage frame and nothing else, so
// the frames have to carry one in the shape the gateway parses.
func TestStreamFramesCarryUsageTheGatewayReads(t *testing.T) {
	res := runResult{
		Text:     "pong",
		Thinking: "thinking about pong",
		Usage:    tokenUsage{Input: 1200, Output: 34, CacheRead: 900, CacheWrite: 12, Reasoning: 7},
	}
	frames := streamFrames("composer-2.5", "chatcmpl-test", res)
	if len(frames) == 0 {
		t.Fatal("no frames")
	}
	if got := string(frames[len(frames)-1]); got != "data: [DONE]\n\n" {
		t.Errorf("last frame = %q; want the terminal [DONE]", got)
	}

	var usage map[string]any
	for _, frame := range frames {
		body := strings.TrimSuffix(strings.TrimPrefix(string(frame), "data: "), "\n\n")
		if body == "[DONE]" {
			continue
		}
		var chunk struct {
			Usage map[string]any `json:"usage"`
		}
		if err := json.Unmarshal([]byte(body), &chunk); err != nil {
			t.Fatalf("frame is not JSON: %v (%s)", err, body)
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
	}
	if usage == nil {
		t.Fatal("no usage frame; the gateway would record this request with no tokens against it")
	}
	// These are the field names the gateway looks for. Renaming any of them
	// silently drops that bucket from the record it publishes.
	for field, want := range map[string]float64{
		"prompt_tokens": 1200, "completion_tokens": 34, "total_tokens": 1234,
	} {
		if got, _ := usage[field].(float64); got != want {
			t.Errorf("usage[%q] = %v; want %v", field, usage[field], want)
		}
	}
	prompt, _ := usage["prompt_tokens_details"].(map[string]any)
	if got, _ := prompt["cached_tokens"].(float64); got != 900 {
		t.Errorf("cached_tokens = %v; want 900", prompt["cached_tokens"])
	}
	if got, _ := prompt["cache_write_tokens"].(float64); got != 12 {
		t.Errorf("cache_write_tokens = %v; want 12", prompt["cache_write_tokens"])
	}
	completion, _ := usage["completion_tokens_details"].(map[string]any)
	if got, _ := completion["reasoning_tokens"].(float64); got != 7 {
		t.Errorf("reasoning_tokens = %v; want 7", completion["reasoning_tokens"])
	}
}

// The host hands usage.handle the record as the request body itself. Decoding
// it as a field of a wrapper yields a zero record every time, which is silent:
// the table just stays empty forever.
func TestUsageHandleDecodesTheShapeTheHostSends(t *testing.T) {
	t.Cleanup(func() {
		usageMu.Lock()
		usageTotal = map[string]*modelUsage{}
		usageMu.Unlock()
	})

	body, err := json.Marshal(pluginapi.UsageRecord{
		Provider: pluginID,
		Model:    "composer-2.5",
		Detail:   pluginapi.UsageDetail{InputTokens: 4242, OutputTokens: 77, TotalTokens: 4319},
	})
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	recordUsage(body)

	// A usage plugin is a global sink, so records for every other provider the
	// gateway serves arrive here too. Counting those would put four other
	// providers' models on a page that speaks for one Cursor account.
	foreign, err := json.Marshal(pluginapi.UsageRecord{
		Provider: "openai-compatible-zai",
		Model:    "glm-5.3",
		Detail:   pluginapi.UsageDetail{InputTokens: 999999, OutputTokens: 999999},
	})
	if err != nil {
		t.Fatalf("marshal foreign record: %v", err)
	}
	recordUsage(foreign)

	observed := gatewayUsage()
	if len(observed) != 1 {
		t.Fatalf("gatewayUsage recorded %d models; want only this plugin's: %+v", len(observed), observed)
	}
	if observed[0].Model != "composer-2.5" {
		t.Errorf("model = %q", observed[0].Model)
	}
	if observed[0].Usage.Requests != 1 {
		t.Errorf("requests = %d; want 1", observed[0].Usage.Requests)
	}
	if observed[0].Usage.InputTokens != 4242 || observed[0].Usage.OutputTokens != 77 {
		t.Errorf("tokens = %d/%d; want 4242/77", observed[0].Usage.InputTokens, observed[0].Usage.OutputTokens)
	}
}

// Without base_url the gateway has no executor for this provider at all, so an
// auth record that omits it can serve nothing while looking valid.
func TestAuthDataAdvertisesTheLoopback(t *testing.T) {
	endpoint, err := loopbackEndpoint()
	if err != nil {
		t.Fatalf("loopback endpoint: %v", err)
	}
	auth, err := authData(storedAuth{AccessToken: "token-value", AuthID: "acct-1"})
	if err != nil {
		t.Fatalf("authData: %v", err)
	}
	if auth.Attributes["base_url"] != endpoint.baseURL() {
		t.Errorf("base_url = %q; want %q", auth.Attributes["base_url"], endpoint.baseURL())
	}
	if !strings.HasPrefix(auth.Attributes["base_url"], "http://127.0.0.1:") {
		t.Errorf("base_url is not loopback: %q", auth.Attributes["base_url"])
	}
	if auth.Attributes["priority"] != "-100" {
		t.Errorf("priority = %q; Cursor must be a lower-tier fallback", auth.Attributes["priority"])
	}
	if got := auth.Attributes["header:X-Session-Affinity"]; got != "$X-Session-Affinity" {
		t.Errorf("session forwarding attribute = %q", got)
	}
	rules, ok := auth.Metadata["request_scoped_errors"].([]map[string]any)
	if !ok || len(rules) != 2 {
		t.Fatalf("request classification rules = %#v", auth.Metadata["request_scoped_errors"])
	}
	for index, phrase := range []string{"no meaningful activity", "does not support client-executed tools"} {
		if rules[index]["status"] != 502 || rules[index]["action"] != "continue" {
			t.Errorf("rule %d = %#v", index, rules[index])
		}
		matches, _ := rules[index]["match"].([]string)
		if len(matches) != 1 || !strings.Contains(matches[0], phrase) {
			t.Errorf("rule %d match = %#v", index, matches)
		}
	}
	account, ok := endpoint.authIDFromKey(auth.Attributes["api_key"])
	if !ok {
		t.Fatal("the api_key on the auth record is not one this endpoint accepts")
	}
	if account != "acct-1" {
		t.Errorf("api_key names %q; want acct-1", account)
	}
	if strings.Contains(auth.Attributes["api_key"], "token-value") {
		t.Error("the api_key carries the account credential")
	}
}
