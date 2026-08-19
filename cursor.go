package main

// Native Go client for Cursor's agent backend.
//
// The wire contract is documented in docs/protocol.md. In short: Connect over
// HTTP/2 to agentn.api5.cursor.sh, package agent.v1. There is no CLI and no
// bundled runtime anywhere in this path; nothing is spawned to serve a request.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	agentEndpoint = "https://agentn.api5.cursor.sh"
	apiEndpoint   = "https://api2.cursor.sh"
	clientVersion = "3.16.29"
)

// cursorClient talks to the agent backend on behalf of one Cursor account.
type cursorClient struct {
	token        string
	machineID    string
	macMachineID string
	version      string
	http         *http.Client

	mu     sync.RWMutex
	models []cursorModel
}

// cursorModel mirrors agent.v1.ModelDetails. The fields are echoed back
// verbatim in a run request, so keep the descriptor the server handed us
// rather than synthesizing one.
type cursorModel struct {
	ModelID          string   `json:"modelId"`
	DisplayModelID   string   `json:"displayModelId"`
	DisplayName      string   `json:"displayName"`
	DisplayNameShort string   `json:"displayNameShort"`
	Aliases          []string `json:"aliases,omitempty"`
	MaxMode          bool     `json:"maxMode"`
}

type tokenUsage struct {
	Input, Output, CacheRead, CacheWrite, Reasoning int
}

type runResult struct {
	Text     string
	Thinking string
	Usage    tokenUsage
}

func newCursorClient(token, machineID, macMachineID string, timeout time.Duration) *cursorClient {
	return &cursorClient{
		token:        token,
		machineID:    machineID,
		macMachineID: macMachineID,
		version:      clientVersion,
		// http.Transport negotiates HTTP/2 for https by default, which this
		// backend requires: forcing HTTP/1.1 gets a bare 464 with no body.
		http: &http.Client{Timeout: timeout},
	}
}

// checksum reproduces Cursor's x-cursor-checksum.
//
// The counter is Math.floor(Date.now()/1e6), not epoch milliseconds, and JS
// bitwise shifts operate mod 32 on an int32 -- so C>>40 is really C>>8 and
// C>>32 is C>>0. A big-integer port yields zero bytes where the real client has
// data. The encoding is unpadded base64url, not standard base64.
func checksum(machineID, macMachineID string) string {
	c := time.Now().UnixMilli() / 1_000_000
	sh := func(n uint) byte { return byte((c >> (n % 32)) & 255) }
	b := []byte{sh(40), sh(32), sh(24), sh(16), sh(8), byte(c & 255)}
	w := byte(165)
	for i := range b {
		b[i] = (b[i] ^ w) + byte(i%256)
		w = b[i]
	}
	enc := base64.RawURLEncoding.EncodeToString(b)
	if macMachineID != "" {
		return enc + machineID + "/" + macMachineID
	}
	return enc + machineID
}

func (c *cursorClient) setHeaders(r *http.Request, contentType string) {
	h := r.Header
	h.Set("authorization", "bearer "+c.token)
	h.Set("content-type", contentType)
	h.Set("connect-protocol-version", "1")
	h.Set("x-cursor-checksum", checksum(c.machineID, c.macMachineID))
	h.Set("x-cursor-client-version", c.version)
	h.Set("x-cursor-client-type", "ide")
	h.Set("x-cursor-client-device-type", "desktop")
	h.Set("x-ghost-mode", "false")
	h.Set("x-session-id", newUUID())
	// x-cursor-client-commit is deliberately absent: the real client only sets
	// it for Anysphere internal users.
}

// frame wraps a payload in a Connect envelope: [flags:1][len:4 BE][payload].
func frame(payload []byte) []byte {
	buf := make([]byte, 5+len(payload))
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
	copy(buf[5:], payload)
	return buf
}

// readFrames walks the Connect envelopes in a response stream. fn returns false
// to stop reading.
func readFrames(r io.Reader, fn func(flags byte, payload []byte) bool) error {
	var hdr [5]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil
			}
			return err
		}
		payload := make([]byte, binary.BigEndian.Uint32(hdr[1:5]))
		if _, err := io.ReadFull(r, payload); err != nil {
			return err
		}
		if !fn(hdr[0], payload) {
			return nil
		}
	}
}

// unary posts a plain JSON request to a Connect unary method.
func (c *cursorClient) unary(ctx context.Context, base, method string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	c.setHeaders(req, "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d: %s", method, resp.StatusCode, truncate(string(raw), 300))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// usableModels asks the backend which models this account may run.
func (c *cursorClient) usableModels(ctx context.Context) ([]cursorModel, error) {
	var out struct {
		Models []cursorModel `json:"models"`
	}
	if err := c.unary(ctx, agentEndpoint, "agent.v1.AgentService/GetUsableModels",
		map[string]any{}, &out); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.models = out.Models
	c.mu.Unlock()
	return out.Models, nil
}

// modelByID returns the server's own descriptor for a model id or alias.
func (c *cursorClient) modelByID(id string) (cursorModel, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, m := range c.models {
		if m.ModelID == id || m.DisplayModelID == id {
			return m, true
		}
		for _, a := range m.Aliases {
			if a == id {
				return m, true
			}
		}
	}
	return cursorModel{}, false
}

type serverFrame struct {
	InteractionUpdate *struct {
		TextDelta     *struct{ Text string } `json:"textDelta"`
		ThinkingDelta *struct{ Text string } `json:"thinkingDelta"`
		TurnEnded     *struct {
			InputTokens      string `json:"inputTokens"`
			OutputTokens     string `json:"outputTokens"`
			CacheReadTokens  string `json:"cacheReadTokens"`
			CacheWriteTokens string `json:"cacheWriteTokens"`
			ReasoningTokens  string `json:"reasoningTokens"`
		} `json:"turnEnded"`
	} `json:"interactionUpdate"`
	Error json.RawMessage `json:"error"`
}

// run executes one turn and streams assistant text to onDelta (which may be nil).
//
// The server may ask the client to execute tools over this bidi stream; those
// messages are ignored, so nothing is ever run on the host serving the request.
func (c *cursorClient) run(ctx context.Context, model, prompt string, onDelta func(string)) (runResult, error) {
	var res runResult

	details, ok := c.modelByID(model)
	if !ok {
		return res, fmt.Errorf("unknown model %q; call GetUsableModels first", model)
	}

	payload, err := json.Marshal(map[string]any{"runRequest": map[string]any{
		"conversationState": map[string]any{}, // required, even when empty
		"action": map[string]any{"userMessageAction": map[string]any{
			"userMessage":    map[string]any{"text": prompt, "messageId": newUUID()},
			"requestContext": map[string]any{},
		}},
		"modelDetails":   details,
		"conversationId": newUUID(),
	}})
	if err != nil {
		return res, err
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		agentEndpoint+"/agent.v1.AgentService/Run", bytes.NewReader(frame(payload)))
	if err != nil {
		return res, err
	}
	c.setHeaders(req, "application/connect+json")

	resp, err := c.http.Do(req)
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return res, fmt.Errorf("run: HTTP %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}

	var text, thinking bytes.Buffer
	var streamErr error
	err = readFrames(resp.Body, func(flags byte, payload []byte) bool {
		var f serverFrame
		if json.Unmarshal(payload, &f) != nil {
			return true
		}
		if len(f.Error) > 0 && string(f.Error) != "null" {
			streamErr = fmt.Errorf("run: %s", truncate(string(f.Error), 300))
			return false
		}
		if flags&0x02 != 0 {
			return false
		}
		u := f.InteractionUpdate
		if u == nil {
			return true
		}
		switch {
		case u.TextDelta != nil:
			text.WriteString(u.TextDelta.Text)
			if onDelta != nil {
				onDelta(u.TextDelta.Text)
			}
		case u.ThinkingDelta != nil:
			thinking.WriteString(u.ThinkingDelta.Text)
		case u.TurnEnded != nil:
			res.Usage = tokenUsage{
				Input:      atoi(u.TurnEnded.InputTokens),
				Output:     atoi(u.TurnEnded.OutputTokens),
				CacheRead:  atoi(u.TurnEnded.CacheReadTokens),
				CacheWrite: atoi(u.TurnEnded.CacheWriteTokens),
				Reasoning:  atoi(u.TurnEnded.ReasoningTokens),
			}
			// turnEnded is the terminal signal. Heartbeats continue on the bidi
			// stream afterwards and no end-of-stream frame need ever arrive, so
			// reading past this point would hang until the timeout.
			return false
		}
		return true
	})
	if streamErr != nil {
		return res, streamErr
	}
	if err != nil {
		return res, err
	}
	res.Text, res.Thinking = text.String(), thinking.String()
	return res, nil
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
