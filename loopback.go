package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The gateway counts only what its own executors serve. A plugin executor is
// not one of them: the plugin host never publishes a usage record, so anything
// served over the executor ABI is missing from the usage queue and from every
// consumer of it. What the gateway does count is a provider whose auth carries
// a base_url, because that binds the provider to the native OpenAI-compatible
// executor, which reads the usage block off the response and records it.
//
// So this plugin serves inference over a loopback OpenAI endpoint of its own
// and points base_url at it. The wire work below is unchanged; it is reached
// over 127.0.0.1 rather than over the ABI, and the gateway does the accounting.
type loopback struct {
	addr   string
	secret string
}

var (
	loopbackOnce sync.Once
	loopbackRef  *loopback
	loopbackErr  error
)

// loopbackEndpoint starts the local endpoint on first use and returns it.
func loopbackEndpoint() (*loopback, error) {
	loopbackOnce.Do(func() { loopbackRef, loopbackErr = startLoopback() })
	return loopbackRef, loopbackErr
}

// baseURL is what an auth record advertises so the host routes inference here.
func (l *loopback) baseURL() string { return "http://" + l.addr + "/v1" }

// keyFor names one account on this endpoint. The host sends it back as the
// bearer token, which is how a request that arrives here says which of several
// signed-in accounts the scheduler picked. The secret half makes the endpoint
// unusable by anything that has not been handed the key.
func (l *loopback) keyFor(authID string) string {
	if authID == "" {
		authID = configuredAuthID
	}
	return l.secret + "." + authID
}

// configuredAuthID names the credential that comes from config rather than from
// a signed-in account. It matches the key rememberCredential files it under.
const configuredAuthID = "configured"

// authIDFromKey verifies the secret half of a key and returns the account half.
func (l *loopback) authIDFromKey(key string) (string, bool) {
	secret, authID, found := strings.Cut(key, ".")
	if !found {
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(secret), []byte(l.secret)) != 1 {
		return "", false
	}
	return authID, true
}

func startLoopback() (*loopback, error) {
	// Loopback only. This endpoint speaks for a paid account, and nothing off
	// this machine has any business reaching it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bind loopback endpoint: %w", err)
	}
	secret := make([]byte, 32)
	if _, err = rand.Read(secret); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("mint loopback key: %w", err)
	}
	l := &loopback{addr: ln.Addr().String(), secret: hex.EncodeToString(secret)}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", l.serveChat)
	mux.HandleFunc("GET /v1/models", l.serveModels)
	srv := &http.Server{
		Handler: mux,
		// The upstream turn is the slow part and it carries its own deadline;
		// this one only has to outlast it.
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	return l, nil
}

// credentialFor resolves the account a request names to the credential this
// plugin holds for it.
func (l *loopback) credentialFor(r *http.Request) (storedAuth, error) {
	key := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	authID, ok := l.authIDFromKey(key)
	if !ok {
		return storedAuth{}, errUnauthorized
	}
	if stored, found := knownCredentials()[authID]; found && stored.AccessToken != "" {
		return stored, nil
	}
	// An account the plugin has not filed yet, and the config credential, both
	// land here. resolveCredential refuses rather than inventing one.
	return resolveCredential(nil)
}

var errUnauthorized = errors.New("unauthorized")

func (l *loopback) serveChat(w http.ResponseWriter, r *http.Request) {
	stored, err := l.credentialFor(r)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errUnauthorized) {
			status = http.StatusUnauthorized
		}
		writeLoopbackError(w, status, err.Error())
		return
	}

	var payload struct {
		chatRequest
		Stream bool `json:"stream"`
	}
	body := http.MaxBytesReader(w, r.Body, 128<<20)
	if err = json.NewDecoder(body).Decode(&payload); err != nil {
		writeLoopbackError(w, http.StatusBadRequest, "decode chat-completions payload: "+err.Error())
		return
	}

	model, id, res, err := runChat(stored, payload.chatRequest, payload.Model, requestSessionID(r))
	if err != nil {
		writeLoopbackError(w, http.StatusBadGateway, err.Error())
		return
	}

	if !payload.Stream {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(completionJSON(model, id, res))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, frame := range streamFrames(model, id, res) {
		if _, err = w.Write(frame); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// requestSessionID returns the stable downstream conversation identity CPA
// forwarded to this provider. X-Session-Affinity is the primary handoff; the
// other names keep the loopback compatible with clients that call it directly.
func requestSessionID(r *http.Request) string {
	if r == nil {
		return ""
	}
	for _, name := range []string{"X-Session-Affinity", "X-Session-ID", "Session-Id", "Session_id", "X-Client-Request-Id"} {
		if value := cleanSessionID(r.Header.Get(name)); value != "" {
			return value
		}
	}
	return ""
}

func (l *loopback) serveModels(w http.ResponseWriter, r *http.Request) {
	stored, err := l.credentialFor(r)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errUnauthorized) {
			status = http.StatusUnauthorized
		}
		writeLoopbackError(w, status, err.Error())
		return
	}
	data := make([]map[string]any, 0)
	for _, model := range catalogFor(stored) {
		data = append(data, map[string]any{"id": model.ID, "object": "model", "owned_by": pluginID})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// writeLoopbackError answers in the shape an OpenAI client expects, so the
// gateway reports the real reason rather than a decode failure on top of it.
func writeLoopbackError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": "cursor_plugin_error"},
	})
}
