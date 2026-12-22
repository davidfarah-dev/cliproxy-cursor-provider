package main

// Native client for Cursor's agent backend.
//
// The wire contract is documented in docs/protocol.md. In short: the Connect
// protocol over HTTP/2 to agentn.api5.cursor.sh, package agent.v1. Nothing is
// spawned to serve a request; this is an HTTP call from the plugin's own process.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// agentEndpoint serves inference and the model catalog. This is not
	// api2.cursor.sh: the aiserver.v1 chat RPCs there are retired and refuse
	// every request regardless of how faithfully a client is imitated.
	agentEndpoint = "https://agentn.api5.cursor.sh"

	// apiEndpoint serves the account plane: login polling, token refresh, and
	// the subscription and usage reads behind the quota view.
	apiEndpoint = "https://api2.cursor.sh"

	// defaultClientVersion is the Cursor build this client was checked against.
	// The backend refuses builds it has retired with "Update Required", so this
	// has to track a version Cursor still accepts. client_version overrides it.
	defaultClientVersion = "3.35.11"

	// connectEndFlag marks the final frame of a Connect stream.
	connectEndFlag = 0x02
)

// clientVersion is the Cursor build requests are presented as.
func clientVersion() string {
	if v := strings.TrimSpace(snapshot().ClientVersion); v != "" {
		return v
	}
	return defaultClientVersion
}

// userAgent identifies this client to the account plane.
func userAgent() string { return "Cursor/" + clientVersion() }

// cursorClient talks to the agent backend on behalf of one Cursor account.
// It is safe for concurrent use.
type cursorClient struct {
	token        string
	machineID    string
	macMachineID string
	http         *http.Client

	// agentBase and accountBase are the two hosts this client talks to. They
	// are fields rather than constants so a test can point them at a local
	// server and exercise the framing, the stall guard and the error paths
	// without reaching Cursor.
	agentBase   string
	accountBase string

	mu     sync.RWMutex
	cached []cursorModel
}

// cursorModel mirrors agent.v1.ModelDetails. A run request echoes the whole
// descriptor back, so keep the one the server sent rather than synthesizing it.
type cursorModel struct {
	ModelID          string   `json:"modelId"`
	DisplayModelID   string   `json:"displayModelId"`
	DisplayName      string   `json:"displayName"`
	DisplayNameShort string   `json:"displayNameShort"`
	Aliases          []string `json:"aliases,omitempty"`
	MaxMode          bool     `json:"maxMode"`
}

// tokenUsage is the backend's own accounting for one turn.
type tokenUsage struct {
	Input      int
	Output     int
	CacheRead  int
	CacheWrite int
	Reasoning  int
}

// runResult is the outcome of one completed turn.
type runResult struct {
	Text     string
	Thinking string
	Usage    tokenUsage
	ToolCall *clientToolCall
	handoff  func()
}

func (r *runResult) commitHandoff() {
	if r == nil || r.handoff == nil {
		return
	}
	r.handoff()
	r.handoff = nil
}

type clientToolCall struct {
	ID        string
	Name      string
	Arguments string
}

func newCursorClient(token, machineID, macMachineID string, timeout time.Duration) *cursorClient {
	return &cursorClient{
		token:        token,
		machineID:    machineID,
		macMachineID: macMachineID,
		agentBase:    agentEndpoint,
		accountBase:  apiEndpoint,
		// http.Transport negotiates HTTP/2 for https by default, which this
		// backend requires: forcing HTTP/1.1 yields a bare 464 with no body.
		http: &http.Client{Timeout: timeout},
	}
}

// models returns the models this account may run, fetching them once and
// caching the result for the life of the client.
func (c *cursorClient) models(ctx context.Context) ([]cursorModel, error) {
	c.mu.RLock()
	cached := c.cached
	c.mu.RUnlock()
	if len(cached) > 0 {
		return cached, nil
	}

	var out struct {
		Models []cursorModel `json:"models"`
	}
	if err := c.unary(ctx, c.agentBase, "agent.v1.AgentService/GetUsableModels", struct{}{}, &out); err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.cached = out.Models
	c.mu.Unlock()
	return out.Models, nil
}

// modelFor resolves a client-visible model and reasoning level to the server's
// descriptor. Cursor encodes reasoning as model-id suffixes, while callers send
// it as reasoning_effort on one canonical model id.
func (c *cursorClient) modelFor(ctx context.Context, id, effort string) (cursorModel, error) {
	models, err := c.models(ctx)
	if err != nil {
		return cursorModel{}, fmt.Errorf("list models: %w", err)
	}
	target := resolveModel(models, id, effort)
	for _, m := range models {
		if m.ModelID == target || m.DisplayModelID == target {
			return m, nil
		}
		for _, alias := range m.Aliases {
			if alias == target {
				return m, nil
			}
		}
	}
	return cursorModel{}, fmt.Errorf("unknown model %q at reasoning effort %q", id, effort)
}

// run executes one turn and returns the assistant's answer with its token usage.
//
// Cursor receives the caller's tools as MCP definitions, which makes its agent
// ask for the same tools Pi advertised. A requested tool pauses this live bidi
// stream; the next OpenAI turn supplies the tool result and resumes it.
func (c *cursorClient) run(ctx context.Context, cancel context.CancelFunc, credentialKey, model, effort, prompt, sessionID string, tools []chatTool) (runResult, error) {
	var res runResult

	details, err := c.modelFor(ctx, model, effort)
	if err != nil {
		cancel()
		return res, err
	}
	if len(tools) > 0 && !cursorModelSupportsClientTools(details.ModelID) {
		cancel()
		return res, fmt.Errorf("Cursor model %s does not support client-executed tools", details.ModelID)
	}

	conversationID := cursorConversationID(sessionID)
	runRequest := map[string]any{
		// conversationState is required even when empty; omitting it fails with
		// "Conversation state is required".
		"conversationState": struct{}{},
		"action": map[string]any{"userMessageAction": map[string]any{
			"userMessage":    map[string]any{"text": prompt, "messageId": newUUID()},
			"requestContext": struct{}{},
		}},
		"modelDetails":             details,
		"conversationId":           conversationID,
		"agentSessionId":           conversationID,
		"harness":                  "pi",
		"clientSupportsSendToUser": false,
	}
	mcpTools := cursorMCPTools(tools)
	if len(mcpTools) > 0 {
		runRequest["mcpTools"] = map[string]any{"mcpTools": mcpTools}
	}
	payload, err := json.Marshal(map[string]any{"runRequest": runRequest})
	if err != nil {
		cancel()
		return res, err
	}

	body, requestWriter, err := c.openRun(ctx, payload, conversationID)
	if err != nil {
		cancel()
		return res, err
	}
	pending := &pendingRun{
		ctx:           ctx,
		cancel:        cancel,
		body:          body,
		writer:        requestWriter,
		credentialKey: credentialKey,
		sessionID:     sessionID,
		mcpTools:      mcpTools,
	}
	pending.startHeartbeats(cursorHeartbeatInterval)

	res, exec, err := pending.readPhase(cursorStallTimeout)
	if err != nil {
		pending.close()
		return res, err
	}
	if exec == nil {
		pending.close()
		return res, nil
	}
	call, err := registerPendingRun(pending, exec)
	if err != nil {
		pending.close()
		return res, err
	}
	res.ToolCall = call
	return res, nil
}

func readCursorPhase(body io.Reader, activity func(meaningful bool)) (runResult, *execServerMessage, error) {
	var res runResult
	var text, thinking bytes.Buffer
	var streamErr error
	var completed bool
	var pendingTool *toolCallStarted
	var exec *execServerMessage

	err := readFrames(body, func(flags byte, payload []byte) bool {
		var f serverFrame
		if json.Unmarshal(payload, &f) != nil {
			return true // forward compatibility: skip frames we cannot parse
		}
		meaningful := f.ExecServerMessage != nil || f.InteractionUpdate == nil || f.InteractionUpdate.Heartbeat == nil
		if activity != nil {
			activity(meaningful)
		}
		if len(f.Error) > 0 && string(f.Error) != "null" {
			streamErr = fmt.Errorf("run: %s", truncate(string(f.Error), 300))
			return false
		}
		if flags&connectEndFlag != 0 {
			return false
		}
		if update := f.InteractionUpdate; update != nil {
			switch {
			case update.TextDelta != nil:
				text.WriteString(update.TextDelta.Text)
			case update.ThinkingDelta != nil:
				thinking.WriteString(update.ThinkingDelta.Text)
			case update.ToolCallStarted != nil:
				copy := *update.ToolCallStarted
				pendingTool = &copy
			case update.TurnEnded != nil:
				completed = true
				res.Usage = update.TurnEnded.usage()
				return false
			}
		}
		if f.ExecServerMessage != nil {
			copy := *f.ExecServerMessage
			if copy.MCPArgs != nil && copy.MCPArgs.ToolCallID == "" && pendingTool != nil {
				copy.MCPArgs.ToolCallID = pendingTool.CallID
			}
			exec = &copy
			return false
		}
		return true
	})
	res.Text, res.Thinking = text.String(), thinking.String()
	switch {
	case streamErr != nil:
		return res, nil, streamErr
	case err != nil:
		return res, nil, err
	case exec != nil:
		return res, exec, nil
	case !completed:
		return res, nil, fmt.Errorf("stream ended after %d characters without closing the turn", text.Len())
	default:
		return res, nil, nil
	}
}

// ---------- transport ----------

func (c *cursorClient) openRun(ctx context.Context, payload []byte, sessionID string) (io.ReadCloser, *io.PipeWriter, error) {
	reader, writer := io.Pipe()
	req, err := c.newRequest(ctx, c.agentBase, "agent.v1.AgentService/Run", "application/connect+json", reader, sessionID)
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, nil, err
	}
	writeDone := make(chan error, 1)
	go func() {
		_, errWrite := writer.Write(frame(payload))
		writeDone <- errWrite
	}()
	resp, err := c.http.Do(req)
	if err != nil {
		_ = reader.Close()
		_ = writer.CloseWithError(err)
		return nil, nil, err
	}
	if errWrite := <-writeDone; errWrite != nil {
		resp.Body.Close()
		_ = reader.Close()
		_ = writer.CloseWithError(errWrite)
		return nil, nil, errWrite
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		_ = reader.Close()
		_ = writer.Close()
		return nil, nil, fmt.Errorf("agent.v1.AgentService/Run: HTTP %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	go func() {
		<-ctx.Done()
		_ = writer.CloseWithError(ctx.Err())
	}()
	return resp.Body, writer, nil
}

// post issues a complete Connect or JSON request. Run uses openRun instead so
// its request side stays writable while Cursor waits for tool results.
func (c *cursorClient) post(ctx context.Context, base, method, contentType string, body []byte, sessionID ...string) (io.ReadCloser, error) {
	var upstreamSession string
	if len(sessionID) > 0 {
		upstreamSession = sessionID[0]
	}
	req, err := c.newRequest(ctx, base, method, contentType, bytes.NewReader(body), upstreamSession)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("%s: HTTP %d: %s", method, resp.StatusCode, truncate(string(raw), 300))
	}
	return resp.Body, nil
}

func (c *cursorClient) newRequest(ctx context.Context, base, method, contentType string, body io.Reader, sessionID string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/"+method, body)
	if err != nil {
		return nil, err
	}

	h := req.Header
	h.Set("authorization", "bearer "+c.token)
	h.Set("content-type", contentType)
	h.Set("connect-protocol-version", "1")
	h.Set("x-cursor-checksum", checksum(c.machineID, c.macMachineID))
	h.Set("x-cursor-client-version", clientVersion())
	h.Set("x-cursor-client-type", "ide")
	h.Set("x-cursor-client-device-type", "desktop")
	h.Set("x-ghost-mode", "false")
	upstreamSessionID := cleanSessionID(sessionID)
	if upstreamSessionID == "" {
		upstreamSessionID = newUUID()
	}
	h.Set("x-session-id", upstreamSessionID)
	// x-cursor-client-commit is deliberately absent: Cursor only sets it for
	// its own internal users.

	return req, nil
}

// unary posts a plain JSON request to a Connect unary method.
func (c *cursorClient) unary(ctx context.Context, base, method string, in, out any) error {
	payload, err := json.Marshal(in)
	if err != nil {
		return err
	}
	body, err := c.post(ctx, base, method, "application/json", payload)
	if err != nil {
		return err
	}
	defer body.Close()

	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// frame wraps a payload in a Connect envelope: [flags:1][length:4 BE][payload].
func frame(payload []byte) []byte {
	buf := make([]byte, 5+len(payload))
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
	copy(buf[5:], payload)
	return buf
}

// readFrames walks the Connect envelopes in a response stream, stopping when fn
// returns false or the stream ends.
func readFrames(r io.Reader, fn func(flags byte, payload []byte) bool) error {
	var header [5]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil
			}
			return err
		}
		payload := make([]byte, binary.BigEndian.Uint32(header[1:5]))
		if _, err := io.ReadFull(r, payload); err != nil {
			return err
		}
		if !fn(header[0], payload) {
			return nil
		}
	}
}

// checksum reproduces Cursor's x-cursor-checksum header.
//
// Two details are easy to get wrong, and every published port gets both wrong.
// The counter is Math.floor(Date.now()/1e6), not epoch milliseconds. And
// JavaScript bitwise shifts operate mod 32 on an int32, so C>>40 is really C>>8
// and C>>32 is C>>0; a big-integer port produces zero bytes where the real
// client has data. The encoding is unpadded base64url, not standard base64.
func checksum(machineID, macMachineID string) string {
	counter := time.Now().UnixMilli() / 1_000_000
	shift := func(n uint) byte { return byte((counter >> (n % 32)) & 0xFF) }
	b := []byte{shift(40), shift(32), shift(24), shift(16), shift(8), byte(counter & 0xFF)}

	prev := byte(165)
	for i := range b {
		b[i] = (b[i] ^ prev) + byte(i%256)
		prev = b[i]
	}

	encoded := base64.RawURLEncoding.EncodeToString(b)
	if macMachineID == "" {
		return encoded + machineID
	}
	return encoded + machineID + "/" + macMachineID
}

// ---------- response frames ----------

// serverFrame is the subset of agent.v1.AgentServerMessage this plugin reads.
// Unknown envelopes are ignored so new server messages cannot break a run.
type serverFrame struct {
	InteractionUpdate *struct {
		TextDelta     *struct{ Text string } `json:"textDelta"`
		ThinkingDelta *struct{ Text string } `json:"thinkingDelta"`
		Heartbeat     *struct{}              `json:"heartbeat"`
		TurnEnded     *turnEnded             `json:"turnEnded"`
		// Tool metadata precedes the execution request on the same stream.
		ToolCallStarted *toolCallStarted `json:"toolCallStarted"`
	} `json:"interactionUpdate"`
	ExecServerMessage *execServerMessage `json:"execServerMessage"`
	Error             json.RawMessage    `json:"error"`
}

type execServerMessage struct {
	ID               uint32            `json:"id"`
	ExecID           string            `json:"execId"`
	MCPArgs          *mcpArgs          `json:"mcpArgs"`
	MCPStateExecArgs *mcpStateExecArgs `json:"mcpStateExecArgs"`
	NativeKind       string            `json:"-"`
	NativeArgs       map[string]any    `json:"-"`
}

func (e *execServerMessage) UnmarshalJSON(raw []byte) error {
	type plain execServerMessage
	var parsed plain
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return err
	}
	*e = execServerMessage(parsed)
	if e.MCPArgs != nil || e.MCPStateExecArgs != nil {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for name, value := range fields {
		if !strings.HasSuffix(name, "Args") && !strings.HasSuffix(name, "Request") {
			continue
		}
		if e.NativeKind != "" {
			return errors.New("Cursor sent multiple native execution requests")
		}
		e.NativeKind = name
		if err := json.Unmarshal(value, &e.NativeArgs); err != nil {
			return err
		}
	}
	return nil
}

type mcpStateExecArgs struct {
	ServerIdentifiers []string `json:"serverIdentifiers"`
	KickOnly          bool     `json:"kickOnly"`
}

type mcpArgs struct {
	Name               string         `json:"name"`
	Args               map[string]any `json:"args"`
	ToolCallID         string         `json:"toolCallId"`
	ProviderIdentifier string         `json:"providerIdentifier"`
	ToolName           string         `json:"toolName"`
	ServerIdentifier   string         `json:"serverIdentifier"`
}

type toolCallStarted struct {
	CallID    string          `json:"callId"`
	ToolName  string          `json:"toolName"`
	ToolCall  json.RawMessage `json:"toolCall"`
	ModelCall string          `json:"modelCallId"`
}

func (t toolCallStarted) name() string {
	if name := strings.TrimSpace(t.ToolName); name != "" {
		return name
	}
	if len(t.ToolCall) > 0 {
		var tool map[string]json.RawMessage
		if json.Unmarshal(t.ToolCall, &tool) == nil {
			for key := range tool {
				if strings.HasSuffix(key, "ToolCall") {
					return key
				}
			}
		}
	}
	return "unnamed"
}

// turnEnded closes a turn. The counts arrive as strings on the wire.
type turnEnded struct {
	InputTokens      string `json:"inputTokens"`
	OutputTokens     string `json:"outputTokens"`
	CacheReadTokens  string `json:"cacheReadTokens"`
	CacheWriteTokens string `json:"cacheWriteTokens"`
	ReasoningTokens  string `json:"reasoningTokens"`
}

func (t turnEnded) usage() tokenUsage {
	return tokenUsage{
		Input:      atoi(t.InputTokens),
		Output:     atoi(t.OutputTokens),
		CacheRead:  atoi(t.CacheReadTokens),
		CacheWrite: atoi(t.CacheWriteTokens),
		Reasoning:  atoi(t.ReasoningTokens),
	}
}

// ---------- helpers ----------

func cursorModelSupportsClientTools(modelID string) bool {
	// Every Fable 5 variant currently accepts text inference but produces only
	// heartbeats when MCP tools are present. Keep text available and fail tool
	// requests before billing time is wasted on a turn that cannot progress.
	return !strings.Contains(strings.ToLower(strings.TrimSpace(modelID)), "fable-5")
}

func clientCallFromExec(exec *execServerMessage) (*clientToolCall, error) {
	if exec == nil || exec.MCPArgs == nil {
		return nil, errors.New("Cursor sent an empty tool execution request")
	}
	name := strings.TrimSpace(exec.MCPArgs.ToolName)
	if name == "" {
		name = strings.TrimPrefix(strings.TrimSpace(exec.MCPArgs.Name), "openai-")
	}
	callID := cleanToolCallID(exec.MCPArgs.ToolCallID)
	if callID == "" {
		callID = "call_" + strings.ReplaceAll(newUUID(), "-", "")
	}
	if name == "" {
		return nil, errors.New("Cursor requested an unnamed tool")
	}
	arguments, err := json.Marshal(exec.MCPArgs.Args)
	if err != nil {
		return nil, fmt.Errorf("marshal Cursor tool arguments: %w", err)
	}
	return &clientToolCall{ID: callID, Name: name, Arguments: string(arguments)}, nil
}

func cleanToolCallID(value string) string {
	original := strings.TrimSpace(value)
	var b strings.Builder
	changed := false
	for _, r := range original {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
			changed = true
		}
	}
	value = b.String()
	if value == "" {
		return ""
	}
	if changed || len(value) > 120 {
		sum := sha256.Sum256([]byte(original))
		suffix := "_" + hex.EncodeToString(sum[:16])
		limit := 120 - len(suffix)
		if len(value) > limit {
			value = value[:limit]
		}
		value += suffix
	}
	return value
}

func cursorMCPTools(tools []chatTool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		if tool.Type != "" && tool.Type != "function" {
			continue
		}
		name := strings.TrimSpace(tool.Function.Name)
		if name == "" {
			continue
		}
		var schema any = map[string]any{"type": "object", "properties": map[string]any{}}
		if len(tool.Function.Parameters) > 0 && string(tool.Function.Parameters) != "null" {
			if err := json.Unmarshal(tool.Function.Parameters, &schema); err != nil {
				continue
			}
		}
		out = append(out, map[string]any{
			"name":               "openai-" + name,
			"providerIdentifier": "openai",
			"toolName":           name,
			"description":        tool.Function.Description,
			"inputSchema":        schema,
		})
	}
	return out
}

func firstSessionID(values ...string) string {
	for _, value := range values {
		if cleaned := cleanSessionID(value); cleaned != "" {
			return cleaned
		}
	}
	return ""
}

func cleanSessionID(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 256 {
		return ""
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return value
}

// cursorConversationID converts an opaque downstream session into the UUID
// shape Cursor uses for conversationId, agentSessionId and x-session-id. UUID
// callers keep their own identity; every other stable value gets a deterministic
// provider-scoped UUID rather than a fresh one per turn.
func cursorConversationID(sessionID string) string {
	sessionID = cleanSessionID(sessionID)
	if sessionID == "" {
		return newUUID()
	}
	if raw, err := parseUUID(sessionID); err == nil {
		return formatUUID(raw)
	}
	sum := sha256.Sum256([]byte("cliproxy-cursor-provider:session:v1\x00" + sessionID))
	var id [16]byte
	copy(id[:], sum[:16])
	id[6] = (id[6] & 0x0f) | 0x50
	id[8] = (id[8] & 0x3f) | 0x80
	return formatUUID(id[:])
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "..."
}

// newUUID returns a random RFC 4122 version 4 UUID.
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("cursor: entropy source failed: " + err.Error())
	}
	b[6] = (b[6] & 0x0F) | 0x40
	b[8] = (b[8] & 0x3F) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---------- account plane ----------
//
// These are the reads Cursor's own dashboard performs, on
// aiserver.v1.DashboardService over the same Connect protocol as inference.
// The older /auth/usage REST endpoint is deliberately not used: it reports a
// single legacy "gpt-4" bucket that has read zero for a long time, so a quota
// view built on it looks healthy and says nothing.

// accountIdentity names the signed-in account.
type accountIdentity struct {
	Email     string `json:"email"`
	AuthID    string `json:"authId"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
}

// accountProfile is the subscription side of the quota view.
type accountProfile struct {
	MembershipType           string `json:"membershipType"`
	IndividualMembershipType string `json:"individualMembershipType"`
	TeamMembershipType       string `json:"teamMembershipType"`
	SubscriptionStatus       string `json:"subscriptionStatus"`
	IsTeamMember             bool   `json:"isTeamMember"`
	IsYearlyPlan             bool   `json:"isYearlyPlan"`
	LastPaymentFailed        bool   `json:"lastPaymentFailed"`
}

// plan reports the effective plan name, preferring the more specific field.
func (p accountProfile) plan() string {
	for _, candidate := range []string{p.IndividualMembershipType, p.TeamMembershipType, p.MembershipType} {
		if candidate != "" {
			return candidate
		}
	}
	return "unknown"
}

// modelSpend is one model's share of the billing period.
type modelSpend struct {
	Model            string
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	Cents            float64
	Tier             int
}

// accountUsage is the usage side of the quota view.
type accountUsage struct {
	Models           []modelSpend
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	Cents            float64
}

// spendLimit is the account's usage-based spending policy.
type spendLimit struct {
	NoUsageBasedAllowed bool `json:"noUsageBasedAllowed"`
	HardLimitDollars    *int `json:"hardLimit"`
}

// identity reads which account a credential belongs to.
func (c *cursorClient) identity(ctx context.Context) (accountIdentity, error) {
	var out accountIdentity
	err := c.unary(ctx, c.accountBase, "aiserver.v1.DashboardService/GetMe", struct{}{}, &out)
	return out, err
}

// spendLimit reads the usage-based spending policy.
func (c *cursorClient) spendLimit(ctx context.Context) (spendLimit, error) {
	var out spendLimit
	err := c.unary(ctx, c.accountBase, "aiserver.v1.DashboardService/GetHardLimit", struct{}{}, &out)
	return out, err
}

// usage reads this billing period's token and spend totals, per model.
func (c *cursorClient) usage(ctx context.Context) (accountUsage, error) {
	// Token counts arrive as strings, so they are decoded through a wire type
	// rather than straight into int64 fields.
	var wire struct {
		Aggregations []struct {
			ModelIntent      string  `json:"modelIntent"`
			InputTokens      string  `json:"inputTokens"`
			OutputTokens     string  `json:"outputTokens"`
			CacheReadTokens  string  `json:"cacheReadTokens"`
			CacheWriteTokens string  `json:"cacheWriteTokens"`
			TotalCents       float64 `json:"totalCents"`
			Tier             int     `json:"tier"`
		} `json:"aggregations"`
		TotalInputTokens      string  `json:"totalInputTokens"`
		TotalOutputTokens     string  `json:"totalOutputTokens"`
		TotalCacheReadTokens  string  `json:"totalCacheReadTokens"`
		TotalCacheWriteTokens string  `json:"totalCacheWriteTokens"`
		TotalCostCents        float64 `json:"totalCostCents"`
	}

	var out accountUsage
	if err := c.unary(ctx, c.accountBase, "aiserver.v1.DashboardService/GetAggregatedUsageEvents", struct{}{}, &wire); err != nil {
		return out, err
	}

	out.InputTokens = atoi64(wire.TotalInputTokens)
	out.OutputTokens = atoi64(wire.TotalOutputTokens)
	out.CacheReadTokens = atoi64(wire.TotalCacheReadTokens)
	out.CacheWriteTokens = atoi64(wire.TotalCacheWriteTokens)
	out.Cents = wire.TotalCostCents

	out.Models = make([]modelSpend, 0, len(wire.Aggregations))
	for _, a := range wire.Aggregations {
		out.Models = append(out.Models, modelSpend{
			Model:            a.ModelIntent,
			InputTokens:      atoi64(a.InputTokens),
			OutputTokens:     atoi64(a.OutputTokens),
			CacheReadTokens:  atoi64(a.CacheReadTokens),
			CacheWriteTokens: atoi64(a.CacheWriteTokens),
			Cents:            a.TotalCents,
			Tier:             a.Tier,
		})
	}
	return out, nil
}

// planAllowance is what a subscription includes each billing cycle, and how
// much of it this cycle has drawn. Cents, as Cursor counts them.
type planAllowance struct {
	PlanName   string
	Price      string
	LimitCents float64
	UsedCents  float64
	// CycleEnd is when the allowance returns. Zero when Cursor did not say.
	CycleStart time.Time
	CycleEnd   time.Time
}

// Remaining is what is left of the allowance, floored at zero.
func (a planAllowance) Remaining() float64 {
	if left := a.LimitCents - a.UsedCents; left > 0 {
		return left
	}
	return 0
}

// UsedPercent is the share of the allowance drawn, or -1 when there is no
// allowance to divide by.
func (a planAllowance) UsedPercent() float64 {
	if a.LimitCents <= 0 {
		return -1
	}
	return a.UsedCents / a.LimitCents * 100
}

// allowance reads the plan and the current billing period.
//
// Two calls rather than one: GetPlanInfo names the plan and its price,
// GetCurrentPeriodUsage carries the numbers that move. A period read that
// reports its own limit wins over the plan's, because the plan describes what
// was bought and the period describes what is in force.
func (c *cursorClient) allowance(ctx context.Context) (planAllowance, error) {
	var plan struct {
		PlanInfo struct {
			PlanName            string  `json:"planName"`
			IncludedAmountCents float64 `json:"includedAmountCents"`
			Price               string  `json:"price"`
			BillingCycleEnd     string  `json:"billingCycleEnd"`
		} `json:"planInfo"`
	}
	var period struct {
		BillingCycleStart string `json:"billingCycleStart"`
		BillingCycleEnd   string `json:"billingCycleEnd"`
		PlanUsage         struct {
			TotalSpend float64 `json:"totalSpend"`
			Remaining  float64 `json:"remaining"`
			Limit      float64 `json:"limit"`
		} `json:"planUsage"`
	}

	var out planAllowance
	if err := c.unary(ctx, c.accountBase, "aiserver.v1.DashboardService/GetPlanInfo", struct{}{}, &plan); err != nil {
		return out, err
	}
	if err := c.unary(ctx, c.accountBase, "aiserver.v1.DashboardService/GetCurrentPeriodUsage", struct{}{}, &period); err != nil {
		return out, err
	}

	out.PlanName = plan.PlanInfo.PlanName
	out.Price = plan.PlanInfo.Price
	out.LimitCents = plan.PlanInfo.IncludedAmountCents
	if period.PlanUsage.Limit > 0 {
		out.LimitCents = period.PlanUsage.Limit
	}
	out.UsedCents = period.PlanUsage.TotalSpend
	out.CycleStart = epochMillis(period.BillingCycleStart)
	out.CycleEnd = epochMillis(period.BillingCycleEnd)
	if out.CycleEnd.IsZero() {
		out.CycleEnd = epochMillis(plan.PlanInfo.BillingCycleEnd)
	}
	return out, nil
}

// epochMillis decodes one of Cursor's millisecond timestamps, which travel as
// decimal strings. An unparseable or absent value is the zero time, not 1970.
func epochMillis(raw string) time.Time {
	ms, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// profile reads the account's subscription state.
func (c *cursorClient) profile(ctx context.Context) (accountProfile, error) {
	var out accountProfile
	err := c.accountGet(ctx, "/auth/full_stripe_profile", &out)
	return out, err
}

// accountGet performs a plain REST read against the account plane, for the
// handful of reads Cursor still serves that way.
func (c *cursorClient) accountGet(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.accountBase+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "Bearer "+c.token)
	req.Header.Set("user-agent", userAgent())
	req.Header.Set("x-cursor-client-version", clientVersion())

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
		return fmt.Errorf("%s: HTTP %d: %s", path, resp.StatusCode, truncate(string(raw), 200))
	}
	return json.Unmarshal(raw, out)
}

func atoi64(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// parseUUID reads the canonical 8-4-4-4-12 hex form back into its 16 bytes.
func parseUUID(value string) ([]byte, error) {
	stripped := strings.ReplaceAll(strings.TrimSpace(value), "-", "")
	if len(stripped) != 32 {
		return nil, fmt.Errorf("uuid %q is not 32 hex digits", value)
	}
	return hex.DecodeString(stripped)
}

// formatUUID renders 16 bytes in the canonical form, without re-stamping the
// version and variant bits: this reverses parseUUID rather than minting an id.
func formatUUID(b []byte) string {
	if len(b) != 16 {
		return ""
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
