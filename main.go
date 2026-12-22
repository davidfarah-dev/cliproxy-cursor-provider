// Command cursor is a CLIProxyAPI plugin that exposes the models on a Cursor
// subscription to any OpenAI-compatible client.
//
// It speaks Cursor's own backends directly over HTTP/2 (see docs/protocol.md):
// no CLI, no bundled runtime, nothing spawned to serve a request. Sign in from
// the management panel and the account's models appear alongside every other
// provider.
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
	"encoding/json"
	"net/http"
	"strconv"
	"time"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const (
	// pluginID must match the artifact filename minus its extension, and is the
	// key under plugins.configs in the host's config.yaml.
	pluginID = "cursor"
	version  = "0.4.3"
	author   = "David Farah"
	repoURL  = "https://github.com/davidfarah2003/cliproxy-cursor-provider"

	// logoDataURI is inlined so the management panel can render the plugin icon
	// without reaching out to a third-party host.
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

// ---------- C ABI ----------

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	C.store_host_api(host)
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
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
func cliproxyPluginShutdown() { _ = shutdownPlugin() }

func shutdownPlugin() error {
	closeAllPendingRuns()
	clearCursorClients()
	clearKnownCredentials()
	return shutdownLoopback()
}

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
	case pluginabi.MethodPluginRegister:
		return okEnvelope(registration())
	case pluginabi.MethodPluginReconfigure:
		if err := applyConfig(body); err != nil {
			return errorEnvelope("invalid_config", err.Error())
		}
		return okEnvelope(registration())
	case pluginabi.MethodPluginShutdown:
		if err := shutdownPlugin(); err != nil {
			return errorEnvelope("shutdown_failed", err.Error())
		}
		return okEnvelope(map[string]any{})

	// Models. model.register publishes what a configured token can see;
	// model.for_auth publishes what one signed-in account can see, which is the
	// path that matters once someone has logged in.
	case pluginabi.MethodModelRegister:
		return okEnvelope(pluginapi.ModelRegistrationResponse{Provider: pluginID, Models: configuredModels()})
	case pluginabi.MethodModelStatic, pluginabi.MethodModelForAuth:
		return modelsForAuth(body)

	// Auth provider, including the browser login flow.
	case pluginabi.MethodAuthIdentifier:
		return okEnvelope(map[string]string{"identifier": pluginID})
	case pluginabi.MethodAuthParse:
		return authParse(body)
	case pluginabi.MethodAuthLoginStart:
		return authLoginStart()
	case pluginabi.MethodAuthLoginPoll:
		return authLoginPoll(body)
	case pluginabi.MethodAuthRefresh:
		return authRefresh(body)

	// Usage observation. The gateway serves this provider through its own
	// OpenAI-compatible executor (see loopback.go), so a record for this
	// plugin's own traffic arrives here like any other provider's.
	case pluginabi.MethodUsageHandle:
		recordUsage(body)
		return okEnvelope(map[string]any{})

	// Management API: the quota view.
	case pluginabi.MethodManagementRegister:
		return okEnvelope(managementRegistration())
	case pluginabi.MethodManagementHandle:
		return managementHandle(body)

	default:
		return errorEnvelope("unknown_method", "unknown method: "+method)
	}
}

func registration() map[string]any {
	return map[string]any{
		"schema_version": pluginabi.SchemaVersion,
		"metadata": pluginapi.Metadata{
			Name:             pluginID,
			Version:          version,
			Author:           author,
			GitHubRepository: repoURL,
			Logo:             logoDataURI,
			ConfigFields: []pluginapi.ConfigField{
				{Name: "access_token", Type: pluginapi.ConfigFieldTypeString, Description: "Optional. A Cursor session token for headless setups. Leave empty and sign in from this panel instead."},
				{Name: "machine_id", Type: pluginapi.ConfigFieldTypeString, Description: "Optional device id paired with access_token. Signing in mints one automatically."},
				{Name: "mac_machine_id", Type: pluginapi.ConfigFieldTypeString, Description: "Optional second device id paired with access_token."},
				{Name: "timeout_seconds", Type: pluginapi.ConfigFieldTypeInteger, Description: "Per-request timeout in seconds. Defaults to 600."},
				{Name: "credential_priority", Type: pluginapi.ConfigFieldTypeInteger, Description: "CPA routing priority. Defaults to -100 so Cursor is a fallback behind first-party subscriptions."},
				{Name: "model_aliases", Type: pluginapi.ConfigFieldTypeString, Description: "Optional alias=cursor-model pairs, comma separated. Registers each alias as a model this account can serve, so it joins the same routing pool as another provider offering that id."},
				{Name: "client_version", Type: pluginapi.ConfigFieldTypeString, Description: "Optional. The Cursor version to present. Set it when Cursor answers \"Update Required\". Defaults to " + defaultClientVersion + "."},
			},
		},
		"capabilities": map[string]any{
			"model_registrar": true,
			"model_provider":  true,
			"auth_provider":   true,
			"usage_plugin":    true,
			"management_api":  true,
		},
	}
}

// ---------- auth provider ----------

func authLoginStart() []byte {
	loginURL, state, err := startLogin()
	if err != nil {
		return errorEnvelope("login_start_failed", err.Error())
	}
	return okEnvelope(pluginapi.AuthLoginStartResponse{
		Provider:  pluginID,
		URL:       loginURL,
		State:     state.encode(),
		ExpiresAt: time.Now().Add(loginExpiry).UTC(),
	})
}

func authLoginPoll(body []byte) []byte {
	var req pluginapi.AuthLoginPollRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return errorEnvelope("invalid_request", "decode login poll request: "+err.Error())
	}
	state, err := decodeLoginState(req.State)
	if err != nil {
		return okEnvelope(pluginapi.AuthLoginPollResponse{
			Status:  pluginapi.AuthLoginStatusError,
			Message: err.Error(),
		})
	}

	ctx, cancel := requestContext(60 * time.Second)
	defer cancel()

	status, stored, err := pollLogin(ctx, httpClient(), state)
	switch {
	case status == loginDenied:
		return okEnvelope(pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusError, Message: err.Error()})
	case err != nil:
		return okEnvelope(pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusError, Message: err.Error()})
	case status == loginPending:
		return okEnvelope(pluginapi.AuthLoginPollResponse{
			Status:  pluginapi.AuthLoginStatusPending,
			Message: "waiting for the browser sign-in to complete",
		})
	}

	auth, err := authData(stored)
	if err != nil {
		return errorEnvelope("endpoint_unavailable", err.Error())
	}
	return okEnvelope(pluginapi.AuthLoginPollResponse{
		Status:  pluginapi.AuthLoginStatusSuccess,
		Message: "signed in to Cursor",
		Auth:    auth,
	})
}

func authRefresh(body []byte) []byte {
	var req pluginapi.AuthRefreshRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return errorEnvelope("invalid_request", "decode refresh request: "+err.Error())
	}
	stored, err := decodeStoredAuth(req.StorageJSON)
	if err != nil {
		return errorEnvelope("invalid_auth", err.Error())
	}
	if stored.RefreshToken == "" {
		// A token supplied through config has no refresh token. Say so rather
		// than reporting a refresh that did not happen.
		return errorEnvelope("not_refreshable", "this credential was configured rather than signed in, so it cannot be refreshed")
	}

	ctx, cancel := requestContext(60 * time.Second)
	defer cancel()

	refreshed, err := refreshAccessToken(ctx, httpClient(), stored)
	if err != nil {
		return errorEnvelope("refresh_failed", err.Error())
	}
	auth, err := authData(refreshed)
	if err != nil {
		return errorEnvelope("endpoint_unavailable", err.Error())
	}
	return okEnvelope(pluginapi.AuthRefreshResponse{
		Auth:             auth,
		NextRefreshAfter: time.Now().Add(refreshInterval).UTC(),
	})
}

// authParse claims an auth file only when it is one this plugin wrote.
func authParse(body []byte) []byte {
	var req pluginapi.AuthParseRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return okEnvelope(pluginapi.AuthParseResponse{Handled: false})
	}
	stored, err := decodeStoredAuth(req.RawJSON)
	if err != nil || stored.Type != pluginID {
		return okEnvelope(pluginapi.AuthParseResponse{Handled: false})
	}
	// A headless install drops in a marker file that names the provider and
	// carries no tokens; the credential then lives in config. Resolve it here
	// so the record the host holds is a real credential either way, and the
	// host's own tooling (the management API's token substitution, for one)
	// sees the same token the executor would use.
	if stored.AccessToken == "" {
		if configured, resolveErr := resolveCredential(req.RawJSON); resolveErr == nil {
			configured.AuthID = stored.AuthID
			stored = configured
		}
	}
	auth, err := authData(stored)
	if err != nil {
		return errorEnvelope("endpoint_unavailable", err.Error())
	}
	return okEnvelope(pluginapi.AuthParseResponse{Handled: true, Auth: auth})
}

// authData renders a stored credential as the host's auth record.
//
// It fails rather than returning a record without a base_url: without one the
// gateway has no executor for this provider at all, and a record that looks
// valid but can serve nothing is worse than a loud refusal.
func authData(stored storedAuth) (pluginapi.AuthData, error) {
	endpoint, err := loopbackEndpoint()
	if err != nil {
		return pluginapi.AuthData{}, err
	}
	stored.Type = pluginID
	rememberCredential(stored)
	raw, _ := json.Marshal(stored)

	id := stored.AuthID
	if id == "" {
		id = pluginID
	}
	auth := pluginapi.AuthData{
		Provider:    pluginID,
		ID:          id,
		FileName:    pluginID + "-" + id + ".json",
		Label:       "Cursor",
		StorageJSON: raw,
		// access_token is what the host substitutes for $TOKEN$ when something
		// outside this plugin needs to call Cursor with this account, which is
		// how the management panel reads the account's quota. Omitting it does
		// not hide the token, it only makes that path fail.
		Metadata: map[string]any{
			"type":         pluginID,
			"access_token": stored.AccessToken,
			// A stalled Cursor attempt is request-scoped, not a broken
			// credential. Let CPA continue to another auth/provider without
			// cooling Cursor and causing a wave of auth_unavailable retries.
			"request_scoped_errors": []map[string]any{
				{
					"status": 502,
					"match":  []string{"Cursor stream produced no meaningful activity"},
					"action": "continue",
				},
				{
					"status": 502,
					"match":  []string{"does not support client-executed tools"},
					"action": "continue",
				},
			},
		},
		// base_url is what binds this provider to the gateway's own
		// OpenAI-compatible executor, which is the only executor that records
		// usage. api_key names this account on that endpoint, so a request
		// arriving there is served with the credential the scheduler picked.
		Attributes: map[string]string{
			"base_url":                  endpoint.baseURL(),
			"api_key":                   endpoint.keyFor(stored.AuthID),
			"priority":                  strconv.Itoa(snapshot().credentialPriority()),
			"header:X-Session-Affinity": "$X-Session-Affinity",
		},
	}
	if stored.RefreshToken != "" {
		// The api_key above makes the host class this as a static key, which it
		// never refreshes. This is a signed-in session, so say so.
		auth.Attributes["auth_kind"] = "oauth"
		auth.Metadata["refresh_interval_seconds"] = int(refreshInterval / time.Second)
		if stored.LastRefresh != "" {
			auth.Metadata["last_refresh"] = stored.LastRefresh
		}
	}
	return auth, nil
}

func decodeStoredAuth(raw []byte) (storedAuth, error) {
	var stored storedAuth
	if len(raw) == 0 {
		return stored, errNoCredential
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return stored, errNoCredential
	}
	return stored, nil
}

// ---------- management API ----------

func managementRegistration() map[string]any {
	return map[string]any{
		"resources": []pluginapi.ResourceRoute{{
			Path:        "/quota",
			Menu:        "Cursor Quota",
			Description: "Plan, subscription state, and this month's usage for each signed-in Cursor account.",
		}},
	}
}

func managementHandle(body []byte) []byte {
	var req pluginapi.ManagementRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return errorEnvelope("invalid_request", "decode management request: "+err.Error())
	}
	page, status := renderQuotaPage()
	return okEnvelope(pluginapi.ManagementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:       page,
	})
}
