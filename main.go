// Command cursor-agent is a CLIProxyAPI standard dynamic-library plugin that
// exposes the models on a Cursor subscription through the Cursor Agent CLI.
//
// It declares two capabilities: model_registrar, to publish the model list, and
// executor, to run chat-completions requests by shelling out to `cursor-agent`.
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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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
	Binary    string `json:"binary"`
	Mode      string `json:"mode"`
	Workspace string `json:"workspace"`
	Timeout   int    `json:"timeout_seconds"`
	APIKey    string `json:"api_key"`
}

var (
	mu      sync.RWMutex
	current = config{Binary: "cursor-agent", Mode: "ask", Timeout: 600}
	// modelCache holds the discovered model ids; empty means "not yet discovered".
	modelCache []string
)

func snapshot() config {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

// There is deliberately no hardcoded fallback model list. If the CLI is absent
// or not logged in, the plugin registers no models at all rather than
// advertising names the gateway would then fail to serve.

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
	case "executor.identifier":
		return okEnvelope(map[string]string{"identifier": pluginID})
	case "executor.execute":
		return execute(body, false)
	case "executor.execute_stream":
		return execute(body, true)
	case "executor.count_tokens":
		// The Cursor Agent CLI reports no token counts, so refuse to invent one.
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
			"ConfigFields": []map[string]any{
				{"Name": "binary", "Type": "string", "Description": "Path to the cursor-agent executable."},
				{"Name": "mode", "Type": "enum", "EnumValues": []string{"ask", "plan", "agent"}, "Description": "Cursor agent mode. ask and plan are read-only."},
				{"Name": "workspace", "Type": "string", "Description": "Workspace directory for the agent."},
				{"Name": "timeout_seconds", "Type": "int", "Description": "Per-request timeout in seconds."},
				{"Name": "api_key", "Type": "string", "Description": "Optional Cursor API key. Leave empty to use the CLI's own login."},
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
	if req.Config.Binary != "" {
		current.Binary = req.Config.Binary
	}
	if req.Config.Mode != "" {
		current.Mode = req.Config.Mode
	}
	if req.Config.Workspace != "" {
		current.Workspace = req.Config.Workspace
	}
	if req.Config.Timeout > 0 {
		current.Timeout = req.Config.Timeout
	}
	if req.Config.APIKey != "" {
		current.APIKey = req.Config.APIKey
	}
	modelCache = nil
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

// discoverModels asks the CLI for the account's model list, caching the result.
func discoverModels() []string {
	mu.RLock()
	cached := modelCache
	mu.RUnlock()
	if len(cached) > 0 {
		return cached
	}

	cfg := snapshot()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, cfg.Binary, "--list-models")
	cmd.Env = commandEnv(cfg)
	out, err := cmd.Output()
	if err != nil {
		// No CLI, or not logged in. Register nothing rather than advertising
		// models this gateway cannot actually serve.
		return nil
	}

	ids := parseModelList(string(out))
	if len(ids) == 0 {
		return nil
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

func commandEnv(cfg config) []string {
	env := []string{"HOME=" + homeDir(), "PATH=" + pathEnv()}
	if cfg.APIKey != "" {
		env = append(env, "CURSOR_API_KEY="+cfg.APIKey)
	}
	return env
}

// pathEnv keeps the host's PATH so a cursor-agent installed under the service
// account's own prefix stays reachable, and appends the usual system prefixes.
func pathEnv() string {
	base := os.Getenv("PATH")
	extra := "/usr/local/bin:/usr/bin:/bin"
	if base == "" {
		return extra
	}
	return base + ":" + extra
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

	text, sessionID, err := runAgent(model, prompt)
	if err != nil {
		return errorEnvelope("upstream_error", err.Error())
	}

	if !stream {
		return okEnvelope(map[string]any{
			"Payload": completionJSON(model, sessionID, text),
			"Headers": map[string][]string{"content-type": {"application/json"}},
		})
	}
	return okEnvelope(map[string]any{
		"headers": map[string][]string{"content-type": {"text/event-stream"}},
		"chunks":  streamChunks(model, sessionID, text),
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

type agentResult struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	IsError   bool   `json:"is_error"`
	Result    string `json:"result"`
	SessionID string `json:"session_id"`
}

func runAgent(model, prompt string) (string, string, error) {
	cfg := snapshot()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.Timeout)*time.Second)
	defer cancel()

	args := []string{"-p", "--output-format", "json"}
	if model != "" {
		args = append(args, "--model", model)
	}
	if cfg.Mode != "" {
		args = append(args, "--mode", cfg.Mode)
	}
	if cfg.Workspace != "" {
		args = append(args, "--workspace", cfg.Workspace)
	}

	cmd := exec.CommandContext(ctx, cfg.Binary, args...)
	cmd.Env = commandEnv(cfg)
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", "", fmt.Errorf("cursor-agent failed: %s", msg)
	}

	var res agentResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); err != nil {
		return "", "", fmt.Errorf("cursor-agent returned unparseable output: %v", err)
	}
	if res.IsError {
		return "", "", fmt.Errorf("cursor-agent reported an error: %s", res.Result)
	}
	return res.Result, res.SessionID, nil
}

// ---------- OpenAI response shaping ----------

// usage is reported as zero because the Cursor Agent CLI does not emit token
// counts. Estimating them would put invented numbers into spend dashboards.
func completionJSON(model, sessionID, text string) []byte {
	payload := map[string]any{
		"id":      "chatcmpl-" + sessionID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]string{"role": "assistant", "content": text},
			"finish_reason": "stop",
		}},
		"usage": map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	}
	raw, _ := json.Marshal(payload)
	return raw
}

// streamChunks renders the completed answer as SSE. The plugin executor returns
// its chunks in one batch, so this is a replay of a finished run rather than
// token-by-token delivery from the model.
func streamChunks(model, sessionID, text string) []map[string]any {
	created := time.Now().Unix()
	frame := func(delta map[string]any, finish any) []byte {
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
		{"Payload": frame(map[string]any{"role": "assistant"}, nil)},
		{"Payload": frame(map[string]any{"content": text}, nil)},
		{"Payload": frame(map[string]any{}, "stop")},
		{"Payload": []byte("data: [DONE]\n\n")},
	}
}
