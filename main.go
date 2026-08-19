// Command cursor-agent is a CLIProxyAPI standard dynamic-library plugin that
// exposes the models on a Cursor subscription to any OpenAI-compatible client.
//
// It speaks Cursor's agent backend directly over HTTP/2 (see docs/protocol.md):
// no CLI, no bundled runtime, nothing spawned to serve a request. It declares
// two capabilities: model_registrar, to publish the account's model list, and
// executor, to run chat-completions requests.
package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static const cliproxy_host_api* stored_host;

static void store_host_api(const cliproxy_host_api* host) {
	stored_host = host;
}
*/
import "C"

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unsafe"
)

const (
	abiVersion uint32 = 1

	// pluginID must match the artifact filename minus its extension.
	pluginID = "cursor-agent"
	version  = "0.1.0"
	author   = "Cotal-AI"
	repoURL  = "https://github.com/Cotal-AI/cliproxy-cursor-provider"

	// logoDataURI is inlined so the management panel can render the plugin
	// icon without reaching out to a third-party host.
	logoDataURI = "data:image/svg+xml;base64,PHN2ZyB4bWxucz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciIHZpZXdCb3g9IjAgMCAyNCAyNCI+PHBhdGggZD0iTTEyIDEuNSAyMS41IDd2MTBMMTIgMjIuNSAyLjUgMTdWN3oiIGZpbGw9IiMxMTEiLz48cGF0aCBkPSJNMTIgMS41IDIxLjUgNyAxMiAxMi41IDIuNSA3eiIgZmlsbD0iI2U2ZTZlNiIvPjxwYXRoIGQ9Ik0yMS41IDd2MTBMMTIgMjIuNXYtMTB6IiBmaWxsPSIjOWE5YTlhIi8+PHBhdGggZD0iTTIuNSA3IDEyIDEyLjV2MTBMMi41IDE3eiIgZmlsbD0iIzVjNWM1YyIvPjwvc3ZnPg=="
)

func main() {}

// ---------- envelope ----------

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func okEnvelope(v any) []byte {
	result, err := json.Marshal(v)
	if err != nil {
		return errorEnvelope("marshal_failed", err.Error())
	}
	raw, _ := json.Marshal(envelope{OK: true, Result: result})
	return raw
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}

// ---------- configuration ----------

// config holds the plugin-owned fields from plugins.configs.cursor-agent.
type config struct {
	// AccessToken is the Cursor session JWT. On a workstation it is the value of
	// cursorAuth/accessToken in Cursor's state.vscdb; on a server it is copied
	// there once. See docs/protocol.md.
	AccessToken  string `json:"access_token"`
	MachineID    string `json:"machine_id"`
	MacMachineID string `json:"mac_machine_id"`
	Timeout      int    `json:"timeout_seconds"`
}

var (
	mu      sync.RWMutex
	current = config{Timeout: 600}
	// modelCache holds the discovered model ids; empty means "not yet discovered".
	modelCache []string
	client     *cursorClient
)

// clientFor returns a client bound to the current config, rebuilding it when the
// credential changes. Returns nil when no token is configured.
func clientFor() *cursorClient {
	cfg := snapshot()
	if cfg.AccessToken == "" {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if client == nil || client.token != cfg.AccessToken {
		timeout := time.Duration(cfg.Timeout) * time.Second
		if timeout <= 0 {
			timeout = 600 * time.Second
		}
		client = newCursorClient(cfg.AccessToken, cfg.MachineID, cfg.MacMachineID, timeout)
	}
	return client
}

func snapshot() config {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

// There is deliberately no hardcoded fallback model list. If the account has no
// token or the backend refuses, the plugin registers no models at all rather
// than advertising names the gateway would then fail to serve.

// ---------- C ABI ----------

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	C.store_host_api(host)
	plugin.abi_version = C.uint32_t(abiVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	var body []byte
	if request != nil && requestLen > 0 {
		body = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw := handleMethod(C.GoString(method), body)
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, length C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
	_ = length
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}

// ---------- method dispatch ----------

func handleMethod(method string, body []byte) []byte {
	switch method {
	case "plugin.register":
		return okEnvelope(registration())
	case "plugin.reconfigure":
		applyConfig(body)
		return okEnvelope(registration())
	case "plugin.shutdown":
		return okEnvelope(map[string]any{})
	case "model.register":
		return okEnvelope(modelRegistration())
	case "auth.identifier":
		return okEnvelope(map[string]string{"identifier": pluginID})
	case "auth.parse":
		return authParse(body)
	case "auth.refresh":
		// The session token is supplied by configuration; there is nothing for
		// the host to rotate. It is a WorkOS session JWT valid ~60 days.
		return okEnvelope(map[string]any{
			"Auth":             authRecord(),
			"NextRefreshAfter": time.Now().Add(24 * time.Hour).UTC(),
		})
	case "executor.identifier":
		return okEnvelope(map[string]string{"identifier": pluginID})
	case "executor.execute":
		return execute(body, false)
	case "executor.execute_stream":
		return execute(body, true)
	case "executor.count_tokens":
		// The backend reports counts only when a turn ends (see runResult.Usage),
		// so there is no pre-flight estimate to give. Refuse to invent one.
		return okEnvelope(map[string]any{"Payload": []byte(`{"total_tokens":0}`)})
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method)
	}
}

func registration() map[string]any {
	return map[string]any{
		"schema_version": 1,
		"metadata": map[string]any{
			"Name":             pluginID,
			"Version":          version,
			"Author":           author,
			"GitHubRepository": repoURL,
			"Logo":             logoDataURI,
			"ConfigFields": []map[string]any{
				{"Name": "access_token", "Type": "string", "Secret": true, "Description": "Cursor session token (cursorAuth/accessToken from Cursor's state.vscdb)."},
				{"Name": "machine_id", "Type": "string", "Description": "telemetry.machineId from Cursor's storage.json. Used for the request checksum."},
				{"Name": "mac_machine_id", "Type": "string", "Description": "telemetry.macMachineId from Cursor's storage.json."},
				{"Name": "timeout_seconds", "Type": "int", "Description": "Per-request timeout in seconds."},
			},
		},
		"capabilities": map[string]any{
			"model_registrar":         true,
			"executor":                true,
			"executor_model_scope":    "static",
			"executor_input_formats":  []string{"chat-completions"},
			"executor_output_formats": []string{"chat-completions"},
		},
	}
}

func applyConfig(body []byte) {
	var req struct {
		ConfigYAML string `json:"config_yaml"`
		Config     config `json:"config"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if req.Config.AccessToken != "" {
		current.AccessToken = req.Config.AccessToken
	}
	if req.Config.MachineID != "" {
		current.MachineID = req.Config.MachineID
	}
	if req.Config.MacMachineID != "" {
		current.MacMachineID = req.Config.MacMachineID
	}
	if req.Config.Timeout > 0 {
		current.Timeout = req.Config.Timeout
	}
	// Drop caches derived from the old credential.
	modelCache = nil
	client = nil
}

// ---------- models ----------

type modelInfo struct {
	ID                         string   `json:"ID"`
	Object                     string   `json:"Object"`
	OwnedBy                    string   `json:"OwnedBy"`
	DisplayName                string   `json:"DisplayName"`
	SupportedGenerationMethods []string `json:"SupportedGenerationMethods"`
	ContextLength              int      `json:"ContextLength"`
	MaxCompletionTokens        int      `json:"MaxCompletionTokens"`
	UserDefined                bool     `json:"UserDefined"`
}

func modelRegistration() map[string]any {
	ids := discoverModels()
	models := make([]modelInfo, 0, len(ids))
	for _, id := range ids {
		models = append(models, modelInfo{
			ID:                         id,
			Object:                     "model",
			OwnedBy:                    pluginID,
			DisplayName:                "Cursor " + id,
			SupportedGenerationMethods: []string{"chat"},
			// The CLI does not publish per-model limits, so these are left at
			// zero rather than guessed; the host treats zero as unspecified.
			ContextLength:       0,
			MaxCompletionTokens: 0,
			UserDefined:         true,
		})
	}
	return map[string]any{"Provider": pluginID, "Models": models}
}

// discoverModels asks the agent backend which models the account may run,
// caching the result until the plugin is reconfigured.
func discoverModels() []string {
	mu.RLock()
	cached := modelCache
	mu.RUnlock()
	if len(cached) > 0 {
		return cached
	}

	c := clientFor()
	if c == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	models, err := c.usableModels(ctx)
	if err != nil || len(models) == 0 {
		// No credential, or the backend refused. Register nothing rather than
		// advertising models this gateway cannot actually serve.
		return nil
	}

	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ModelID)
	}
	mu.Lock()
	modelCache = ids
	mu.Unlock()
	return ids
}

// parseModelList accepts either a JSON array or newline-delimited output, since
// the CLI's list format is not contractually stable.
func parseModelList(out string) []string {
	trimmed := strings.TrimSpace(out)
	if strings.HasPrefix(trimmed, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
			return arr
		}
		var objs []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal([]byte(trimmed), &objs); err == nil {
			ids := make([]string, 0, len(objs))
			for _, o := range objs {
				if o.ID != "" {
					ids = append(ids, o.ID)
				} else if o.Name != "" {
					ids = append(ids, o.Name)
				}
			}
			return ids
		}
		return nil
	}
	var ids []string
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*"))
		if line == "" || strings.ContainsAny(line, " \t") {
			continue
		}
		ids = append(ids, line)
	}
	return ids
}

// homeDir resolves the home directory the Cursor CLI reads its login from.
func homeDir() string {
	if dir, err := os.UserHomeDir(); err == nil && dir != "" {
		return dir
	}
	return os.Getenv("HOME")
}

// ---------- execution ----------

type executorRequest struct {
	Model   string `json:"Model"`
	Format  string `json:"Format"`
	Stream  bool   `json:"Stream"`
	Payload []byte `json:"Payload"`
}

type chatRequest struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

func execute(body []byte, stream bool) []byte {
	var req executorRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return errorEnvelope("invalid_request", "decode executor request: "+err.Error())
	}

	var chat chatRequest
	if err := json.Unmarshal(req.Payload, &chat); err != nil {
		return errorEnvelope("invalid_request", "decode chat-completions payload: "+err.Error())
	}

	model := req.Model
	if model == "" {
		model = chat.Model
	}
	prompt := flattenMessages(chat)
	if prompt == "" {
		return errorEnvelope("invalid_request", "no prompt content in messages")
	}

	res, err := runAgent(model, prompt, nil)
	if err != nil {
		return errorEnvelope("upstream_error", err.Error())
	}
	sessionID := newUUID()

	if !stream {
		return okEnvelope(map[string]any{
			"Payload": completionJSON(model, sessionID, res),
			"Headers": map[string][]string{"content-type": {"application/json"}},
		})
	}
	return okEnvelope(map[string]any{
		"headers": map[string][]string{"content-type": {"text/event-stream"}},
		"chunks":  streamChunks(model, sessionID, res),
	})
}

// flattenMessages collapses an OpenAI message array into a single prompt, since
// the Cursor Agent CLI accepts one prompt rather than a conversation array.
func flattenMessages(chat chatRequest) string {
	var b strings.Builder
	for _, m := range chat.Messages {
		text := contentText(m.Content)
		if text == "" {
			continue
		}
		switch m.Role {
		case "system":
			b.WriteString(text)
		case "user":
			b.WriteString("\n\nUser: ")
			b.WriteString(text)
		case "assistant":
			b.WriteString("\n\nAssistant: ")
			b.WriteString(text)
		default:
			b.WriteString("\n\n")
			b.WriteString(text)
		}
	}
	return strings.TrimSpace(b.String())
}

// contentText handles both the string and the content-part array forms.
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
		if p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// runAgent executes one turn against the agent backend. Nothing is spawned:
// this is an HTTP/2 request from this process.
func runAgent(model, prompt string, onDelta func(string)) (runResult, error) {
	c := clientFor()
	if c == nil {
		return runResult{}, fmt.Errorf("no access_token configured for %s", pluginID)
	}
	cfg := snapshot()
	timeout := time.Duration(cfg.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 600 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// modelByID reads the cached descriptor; populate it if this is a cold start.
	if _, ok := c.modelByID(model); !ok {
		if _, err := c.usableModels(ctx); err != nil {
			return runResult{}, fmt.Errorf("list models: %w", err)
		}
	}
	return c.run(ctx, model, prompt, onDelta)
}

// ---------- OpenAI response shaping ----------

// completionJSON renders the finished turn. Token counts are the backend's own,
// taken from the turnEnded frame, not estimated.
func completionJSON(model, sessionID string, res runResult) []byte {
	payload := map[string]any{
		"id":      "chatcmpl-" + sessionID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]string{"role": "assistant", "content": res.Text},
			"finish_reason": "stop",
		}},
		"usage": map[string]int{
			"prompt_tokens":     res.Usage.Input,
			"completion_tokens": res.Usage.Output,
			"total_tokens":      res.Usage.Input + res.Usage.Output,
		},
	}
	raw, _ := json.Marshal(payload)
	return raw
}

// streamChunks renders the answer as SSE. The plugin executor interface returns
// its chunks in one batch, so this is a replay of a finished run; the backend
// itself does stream, and run() exposes those deltas via its callback.
func streamChunks(model, sessionID string, res runResult) []map[string]any {
	created := time.Now().Unix()
	sseFrame := func(delta map[string]any, finish any) []byte {
		payload := map[string]any{
			"id":      "chatcmpl-" + sessionID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		}
		raw, _ := json.Marshal(payload)
		return []byte("data: " + string(raw) + "\n\n")
	}
	return []map[string]any{
		{"Payload": sseFrame(map[string]any{"role": "assistant"}, nil)},
		{"Payload": sseFrame(map[string]any{"content": res.Text}, nil)},
		{"Payload": sseFrame(map[string]any{}, "stop")},
		{"Payload": []byte("data: [DONE]\n\n")},
	}
}

// ---------- auth provider ----------
//
// The credential is configured rather than brokered: this plugin is handed a
// Cursor session token via plugins.configs.cursor-agent.access_token. There is
// no browser login to drive from here, so auth_provider is deliberately not
// advertised and the host never offers a login button that could not work.
//
// The auth record below carries no secret. It exists so the host has something
// to bind the provider to and so the account shows up in the management panel.

func authRecord() map[string]any {
	storage, _ := json.Marshal(map[string]string{"type": pluginID})
	return map[string]any{
		"Provider":    pluginID,
		"ID":          pluginID,
		"FileName":    pluginID + ".json",
		"Label":       "Cursor",
		"StorageJSON": storage,
		"Metadata":    map[string]any{"type": pluginID},
	}
}

func authParse(body []byte) []byte {
	var req struct {
		StorageJSON []byte `json:"StorageJSON"`
		FileName    string `json:"FileName"`
	}
	_ = json.Unmarshal(body, &req)

	var probe struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(req.StorageJSON, &probe)
	if probe.Type != pluginID {
		return okEnvelope(map[string]any{"Handled": false})
	}
	return okEnvelope(map[string]any{"Handled": true, "Auth": authRecord()})
}
