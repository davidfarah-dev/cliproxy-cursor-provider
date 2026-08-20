// Command cursor is a CLIProxyAPI standard dynamic-library plugin that exposes
// the models on a Cursor subscription to any OpenAI-compatible client.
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
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unsafe"

	"gopkg.in/yaml.v3"
)

const (
	abiVersion uint32 = 1

	// pluginID must match the artifact filename minus its extension, and is the
	// key under plugins.configs in the host's config.yaml.
	pluginID = "cursor"
	version  = "0.1.0"
	author   = "Cotal-AI"
	repoURL  = "https://github.com/Cotal-AI/cliproxy-cursor-provider"

	// defaultTimeout bounds one turn. Agent turns are long; this is not a
	// connect timeout.
	defaultTimeout = 600 * time.Second

	// logoDataURI is inlined so the management panel can render the plugin icon
	// without reaching out to a third-party host.
	logoDataURI = "data:image/svg+xml;base64,PHN2ZyB4bWxucz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciIHZpZXdCb3g9IjAgMCAyNCAyNCI+PHBhdGggZD0iTTEyIDEuNSAyMS41IDd2MTBMMTIgMjIuNSAyLjUgMTdWN3oiIGZpbGw9IiMxMTEiLz48cGF0aCBkPSJNMTIgMS41IDIxLjUgNyAxMiAxMi41IDIuNSA3eiIgZmlsbD0iI2U2ZTZlNiIvPjxwYXRoIGQ9Ik0yMS41IDd2MTBMMTIgMjIuNXYtMTB6IiBmaWxsPSIjOWE5YTlhIi8+PHBhdGggZD0iTTIuNSA3IDEyIDEyLjV2MTBMMi41IDE3eiIgZmlsbD0iIzVjNWM1YyIvPjwvc3ZnPg=="
)

func main() {}

// ---------- envelope ----------

// envelope is the host's reply wrapper for every plugin call.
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

// config holds the plugin-owned fields from plugins.configs.cursor. The host
// hands them over as YAML, so the tags are yaml tags.
type config struct {
	// AccessToken is the Cursor session JWT. On a workstation it is the value of
	// cursorAuth/accessToken in Cursor's state.vscdb; on a server it is copied
	// there once. See docs/protocol.md.
	AccessToken string `yaml:"access_token"`
	// MachineID and MacMachineID are Cursor's telemetry ids, which feed the
	// request checksum.
	MachineID    string `yaml:"machine_id"`
	MacMachineID string `yaml:"mac_machine_id"`
	Timeout      int    `yaml:"timeout_seconds"`
}

// timeout is the configured per-turn bound, or the default when unset.
func (c config) timeout() time.Duration {
	if c.Timeout <= 0 {
		return defaultTimeout
	}
	return time.Duration(c.Timeout) * time.Second
}

var (
	mu      sync.RWMutex
	current config
	client  *cursorClient
)

func snapshot() config {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

// clientFor returns a client bound to the current config, rebuilding it when the
// credential changes. It returns nil when no token is configured; the callers
// then register no models and refuse to execute, rather than guessing.
func clientFor() *cursorClient {
	cfg := snapshot()
	if cfg.AccessToken == "" {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if client == nil || client.token != cfg.AccessToken {
		client = newCursorClient(cfg.AccessToken, cfg.MachineID, cfg.MacMachineID, cfg.timeout())
	}
	return client
}

// applyConfig adopts the settings the host sends with plugin.reconfigure.
//
// The host does not send a JSON object. It sends the plugin's own YAML block
// from config.yaml, base64-encoded, under config_yaml; a []byte field decodes
// that base64 for us. Reading it any other way leaves the plugin with no
// credential and no models, which is exactly what it did until this was
// measured against a running host.
func applyConfig(body []byte) error {
	var req struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return fmt.Errorf("decode reconfigure request: %w", err)
	}
	if len(req.ConfigYAML) == 0 {
		return errors.New("reconfigure carried no config_yaml")
	}

	var cfg config
	if err := yaml.Unmarshal(req.ConfigYAML, &cfg); err != nil {
		return fmt.Errorf("parse plugin config: %w", err)
	}

	mu.Lock()
	defer mu.Unlock()
	current = cfg
	// Drop the client, and with it the model cache derived from the old
	// credential.
	client = nil
	return nil
}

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
	writeResponse(response, handleMethod(C.GoString(method), body))
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, _ C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {}

// writeResponse hands the host a copy it owns; it frees it through
// cliproxyPluginFree.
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
		if err := applyConfig(body); err != nil {
			return errorEnvelope("invalid_config", err.Error())
		}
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
		// The session token is supplied by configuration, so there is nothing
		// for the host to rotate.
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
		// The backend reports counts only when a turn ends, so there is no
		// pre-flight estimate to give. Refuse to invent one.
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
		// auth_provider is deliberately absent. Cursor has no OAuth flow this
		// plugin can drive, so advertising it would put a login button in the
		// management panel that cannot do anything but fail.
		"capabilities": map[string]any{
			"model_registrar":         true,
			"executor":                true,
			"executor_model_scope":    "static",
			"executor_input_formats":  []string{"chat-completions"},
			"executor_output_formats": []string{"chat-completions"},
		},
	}
}

// ---------- models ----------

// modelInfo is one entry in the host's model registry.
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

// modelRegistration publishes the models this account may actually run. If
// there is no credential, or the backend refuses, it publishes none rather than
// advertising names the gateway would then fail to serve.
func modelRegistration() map[string]any {
	models := make([]modelInfo, 0)

	if c := clientFor(); c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		available, err := c.models(ctx)
		if err == nil {
			for _, m := range available {
				name := m.DisplayName
				if name == "" {
					name = m.ModelID
				}
				models = append(models, modelInfo{
					ID:                         m.ModelID,
					Object:                     "model",
					OwnedBy:                    pluginID,
					DisplayName:                name,
					SupportedGenerationMethods: []string{"chat"},
					// The backend's model descriptor carries no context window
					// or output cap, so these stay at zero rather than being
					// guessed; the host reads zero as unspecified.
					ContextLength:       0,
					MaxCompletionTokens: 0,
					UserDefined:         true,
				})
			}
		}
	}

	return map[string]any{"Provider": pluginID, "Models": models}
}

// ---------- execution ----------

// executorRequest is the host's envelope around an OpenAI-shaped payload.
type executorRequest struct {
	Model   string `json:"Model"`
	Payload []byte `json:"Payload"`
}

// chatRequest is the subset of the chat-completions body this plugin honours.
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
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
	prompt := flattenMessages(chat.Messages)
	if prompt == "" {
		return errorEnvelope("invalid_request", "no prompt content in messages")
	}

	c := clientFor()
	if c == nil {
		return errorEnvelope("not_configured", "no access_token configured for "+pluginID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), snapshot().timeout())
	defer cancel()

	res, err := c.run(ctx, model, prompt)
	if err != nil {
		return errorEnvelope("upstream_error", err.Error())
	}

	id := "chatcmpl-" + newUUID()
	if !stream {
		return okEnvelope(map[string]any{
			"Payload": completionJSON(model, id, res),
			"Headers": map[string][]string{"content-type": {"application/json"}},
		})
	}
	return okEnvelope(map[string]any{
		"headers": map[string][]string{"content-type": {"text/event-stream"}},
		"chunks":  streamChunks(model, id, res),
	})
}

// flattenMessages collapses an OpenAI message array into a single prompt. The
// agent backend takes one user message per turn rather than a conversation
// array, so a multi-turn exchange is rendered as labelled text.
func flattenMessages(messages []chatMessage) string {
	var b strings.Builder
	for _, m := range messages {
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

// contentText handles both the string and the content-part array forms of an
// OpenAI message body.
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
		b.WriteString(p.Text)
	}
	return b.String()
}

// ---------- OpenAI response shaping ----------

// completionJSON renders the finished turn. Token counts are the backend's own,
// read from the frame that closes the turn, not estimated.
func completionJSON(model, id string, res runResult) []byte {
	raw, _ := json.Marshal(map[string]any{
		"id":      id,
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
	})
	return raw
}

// streamChunks renders the answer as SSE. The host's executor interface takes
// its chunks in one batch, so this replays a finished run rather than emitting
// live deltas: the response is correct, the timing is not incremental. That is
// a limit of the host interface, not of the backend, which does stream.
func streamChunks(model, id string, res runResult) []map[string]any {
	created := time.Now().Unix()
	frame := func(delta map[string]any, finish any) map[string]any {
		raw, _ := json.Marshal(map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		})
		return map[string]any{"Payload": []byte("data: " + string(raw) + "\n\n")}
	}
	return []map[string]any{
		frame(map[string]any{"role": "assistant"}, nil),
		frame(map[string]any{"content": res.Text}, nil),
		frame(map[string]any{}, "stop"),
		{"Payload": []byte("data: [DONE]\n\n")},
	}
}

// ---------- auth record ----------
//
// The credential is configured, not brokered: the host hands this plugin a
// Cursor session token through plugins.configs.cursor.access_token. There is no
// login to drive from here, which is why registration() does not advertise
// auth_provider.
//
// The record below carries no secret. It exists so the host has something to
// bind the provider to and so the account appears in the management panel.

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

// authParse claims an auth file only when it is one this plugin wrote.
func authParse(body []byte) []byte {
	var req struct {
		StorageJSON []byte `json:"StorageJSON"`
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
