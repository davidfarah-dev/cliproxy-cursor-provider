package main

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// modelDiscoveryTimeout bounds a model catalog read. It is short: the host
// blocks on this while starting up.
const modelDiscoveryTimeout = 30 * time.Second

// configuredModels publishes the catalog reachable with a configured token, and
// nothing at all when there is no such token. Accounts that signed in are
// published through model.for_auth instead.
func configuredModels() []pluginapi.ModelInfo {
	stored, ok := snapshot().credential()
	if !ok {
		return []pluginapi.ModelInfo{}
	}
	return catalogFor(stored)
}

// modelsForAuth publishes the catalog one signed-in account can run.
func modelsForAuth(body []byte) []byte {
	var req struct {
		StorageJSON []byte `json:"StorageJSON"`
	}
	_ = json.Unmarshal(body, &req)

	stored, err := decodeStoredAuth(req.StorageJSON)
	if err != nil {
		// Fall back to a configured token so a headless install still lists
		// models; with neither, this returns an empty catalog.
		return okEnvelope(pluginapi.ModelResponse{Provider: pluginID, Models: configuredModels()})
	}
	rememberCredential(stored)
	return okEnvelope(pluginapi.ModelResponse{Provider: pluginID, Models: catalogFor(stored)})
}

// catalogFor asks the backend which models a credential may run and renders
// them for the host, plus any configured aliases.
//
// If the backend refuses, this publishes nothing rather than advertising names
// the gateway would then fail to serve.
func catalogFor(stored storedAuth) []pluginapi.ModelInfo {
	ctx, cancel := context.WithTimeout(context.Background(), modelDiscoveryTimeout)
	defer cancel()

	available, err := clientFor(stored).models(ctx)
	if err != nil {
		return []pluginapi.ModelInfo{}
	}

	known := make(map[string]struct{}, len(available))
	out := make([]pluginapi.ModelInfo, 0, len(available))
	for _, m := range available {
		known[m.ModelID] = struct{}{}
		out = append(out, modelInfo(m.ModelID, displayName(m)))
	}

	// An alias is an extra id this account will answer to. Registering it lets a
	// request for an id another provider also serves reach either of them, which
	// is what makes falling back to Cursor automatic when the other is spent.
	for alias, target := range snapshot().aliases() {
		if _, ok := known[target]; !ok {
			continue // never advertise an alias for a model this account lacks
		}
		if _, ok := known[alias]; ok {
			continue // the account already serves that id under its own name
		}
		out = append(out, modelInfo(alias, "Cursor "+alias+" (via "+target+")"))
	}
	return out
}

func modelInfo(id, name string) pluginapi.ModelInfo {
	return pluginapi.ModelInfo{
		ID:                         id,
		Object:                     "model",
		OwnedBy:                    pluginID,
		DisplayName:                name,
		SupportedGenerationMethods: []string{"chat"},
		// The backend's model descriptor carries no context window or output
		// cap, so these stay at zero rather than being guessed; the host reads
		// zero as unspecified.
		UserDefined: true,
	}
}

func displayName(m cursorModel) string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	return m.ModelID
}

// resolveModel maps a requested id onto the Cursor model that serves it,
// following a configured alias when the id is one.
func resolveModel(requested string) string {
	if target, ok := snapshot().aliases()[strings.TrimSpace(requested)]; ok {
		return target
	}
	return requested
}
