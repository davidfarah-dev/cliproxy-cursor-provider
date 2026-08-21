package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// modelDiscoveryTimeout bounds a model catalog read. It is short: the host
// blocks on this while starting up.
const (
	modelDiscoveryTimeout = 30 * time.Second
	metadataCatalogURL    = "https://models.dev/api.json"
	metadataCacheTTL      = 24 * time.Hour
)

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

	stored, err := resolveCredential(req.StorageJSON)
	if err != nil {
		return okEnvelope(pluginapi.ModelResponse{Provider: pluginID, Models: []pluginapi.ModelInfo{}})
	}
	rememberCredential(stored)
	return okEnvelope(pluginapi.ModelResponse{Provider: pluginID, Models: catalogFor(stored)})
}

// catalogFor asks the backend which models a credential may run and renders a
// canonical catalog. Cursor publishes reasoning and speed as model-id suffixes;
// the public catalog publishes one family id and advertises the reasoning
// levels that family actually has. Requests select the concrete Cursor id from
// reasoning_effort instead of making each effort a separate model.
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
	return canonicalCatalog(available, loadModelMetadata(ctx))
}

func canonicalCatalog(available []cursorModel, metadata modelMetadataCatalog) []pluginapi.ModelInfo {
	byID := make(map[string]cursorModel, len(available))
	families := make(map[string][]cursorModel)
	for _, m := range available {
		byID[m.ModelID] = m
		family, _, variant := canonicalModelID(m.ModelID)
		if variant {
			families[family] = append(families[family], m)
		}
	}

	ids := make([]string, 0, len(byID)+len(families))
	seen := make(map[string]struct{}, len(byID)+len(families))
	for id := range byID {
		_, _, variant := canonicalModelID(id)
		if variant {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for family := range families {
		if _, ok := seen[family]; ok {
			continue
		}
		seen[family] = struct{}{}
		ids = append(ids, family)
	}
	for alias := range snapshot().aliases() {
		if _, ok := seen[alias]; ok {
			continue
		}
		seen[alias] = struct{}{}
		ids = append(ids, alias)
	}
	sort.Strings(ids)

	out := make([]pluginapi.ModelInfo, 0, len(ids))
	for _, id := range ids {
		native, nativeOK := byID[id]
		variants := families[id]
		if target, alias := snapshot().aliases()[id]; alias {
			if m, ok := byID[target]; ok {
				native, nativeOK = m, true
				family, _, variant := canonicalModelID(target)
				if variant {
					variants = families[family]
				}
			} else {
				continue
			}
		}

		name := id
		if nativeOK {
			name = displayName(native)
		} else if len(variants) > 0 {
			name = canonicalDisplayName(variants[0], id)
		}
		info := modelInfo(id, name, metadata[id])
		levels := reasoningLevels(variants)
		if len(levels) == 0 && nativeOK {
			family, _, variant := canonicalModelID(native.ModelID)
			if variant {
				levels = reasoningLevels(families[family])
			}
		}
		if len(levels) > 0 {
			info.SupportedParameters = []string{"reasoning_effort"}
			info.Thinking = &pluginapi.ThinkingSupport{Levels: levels}
		}
		out = append(out, info)
	}
	return out
}

func canonicalDisplayName(m cursorModel, id string) string {
	name := displayName(m)
	for _, suffix := range []string{" Thinking Max", " Thinking Xhigh", " Thinking High", " Thinking Medium", " Thinking Low", " Max", " Xhigh", " High", " Medium", " Minimal", " Low", " None", " Fast"} {
		name = strings.TrimSuffix(name, suffix)
	}
	if strings.TrimSpace(name) == "" || name == m.ModelID {
		return id
	}
	return name
}

type modelMetadata struct {
	Context int64
	Output  int64
}

type modelMetadataCatalog map[string]modelMetadata

func modelInfo(id, name string, metadata modelMetadata) pluginapi.ModelInfo {
	return pluginapi.ModelInfo{
		ID:                         id,
		Object:                     "model",
		OwnedBy:                    pluginID,
		DisplayName:                name,
		SupportedGenerationMethods: []string{"chat"},
		ContextLength:              metadata.Context,
		MaxCompletionTokens:        metadata.Output,
		UserDefined:                true,
	}
}

var metadataCache struct {
	sync.RWMutex
	catalog   modelMetadataCatalog
	fetchedAt time.Time
}

// loadModelMetadata enriches Cursor's availability catalog from model-owner
// metadata. The Cursor endpoint decides what this account can run; models.dev
// supplies only capabilities. A failed refresh reuses the last verified catalog.
// An unknown or ambiguous model stays available with unspecified limits.
func loadModelMetadata(ctx context.Context) modelMetadataCatalog {
	metadataCache.RLock()
	cached, fetchedAt := metadataCache.catalog, metadataCache.fetchedAt
	metadataCache.RUnlock()
	if len(cached) > 0 && time.Since(fetchedAt) < metadataCacheTTL {
		return cached
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataCatalogURL, nil)
	if err != nil {
		return cached
	}
	req.Header.Set("User-Agent", "cliproxy-cursor-provider/"+version)
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return cached
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return cached
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return cached
	}
	catalog := parseModelMetadata(raw)
	if len(catalog) == 0 {
		return cached
	}
	metadataCache.Lock()
	metadataCache.catalog, metadataCache.fetchedAt = catalog, time.Now()
	metadataCache.Unlock()
	return catalog
}

func parseModelMetadata(raw []byte) modelMetadataCatalog {
	var providers map[string]struct {
		Models map[string]struct {
			ID    string `json:"id"`
			Limit struct {
				Context int64 `json:"context"`
				Output  int64 `json:"output"`
			} `json:"limit"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &providers) != nil {
		return nil
	}
	out := modelMetadataCatalog{}
	for _, id := range ownerCatalogCandidates(providers) {
		provider := providers[id.Provider]
		for _, candidate := range id.ModelIDs {
			model, ok := provider.Models[candidate]
			if !ok {
				continue
			}
			metadata := modelMetadata{Context: model.Limit.Context, Output: model.Limit.Output}
			if metadata.Context <= 0 {
				continue
			}
			if existing, exists := out[id.CanonicalID]; exists && existing != metadata {
				delete(out, id.CanonicalID) // ambiguity fails closed
				break
			}
			out[id.CanonicalID] = metadata
			break
		}
	}
	return out
}

type ownerCatalogCandidate struct {
	CanonicalID string
	Provider    string
	ModelIDs    []string
}

func ownerCatalogCandidates(providers map[string]struct {
	Models map[string]struct {
		ID    string `json:"id"`
		Limit struct {
			Context int64 `json:"context"`
			Output  int64 `json:"output"`
		} `json:"limit"`
	} `json:"models"`
}) []ownerCatalogCandidate {
	var out []ownerCatalogCandidate
	addProvider := func(provider string, rewrite func(string) []string) {
		for modelID := range providers[provider].Models {
			canonical := canonicalOwnerModelID(provider, modelID)
			if canonical == "" {
				continue
			}
			out = append(out, ownerCatalogCandidate{CanonicalID: canonical, Provider: provider, ModelIDs: rewrite(modelID)})
		}
	}
	identity := func(id string) []string { return []string{id} }
	addProvider("openai", identity)
	addProvider("anthropic", func(id string) []string {
		canonical := strings.TrimPrefix(id, "claude-")
		return []string{id, canonical}
	})
	addProvider("google", identity)
	addProvider("xai", identity)
	addProvider("zai", identity)
	addProvider("deepseek", identity)
	addProvider("moonshotai", identity)
	return out
}

func canonicalOwnerModelID(provider, id string) string {
	switch provider {
	case "anthropic":
		if !strings.HasPrefix(id, "claude-") {
			return ""
		}
		switch id {
		case "claude-opus-5", "claude-fable-5", "claude-sonnet-5":
			return strings.TrimPrefix(id, "claude-")
		default:
			return id
		}
	case "google":
		if strings.HasPrefix(id, "gemini-") {
			return id
		}
	case "xai":
		if strings.HasPrefix(id, "grok-") {
			return id
		}
	case "openai":
		if strings.HasPrefix(id, "gpt-") || id == "codex-auto-review" {
			return id
		}
	case "zai":
		if strings.HasPrefix(id, "glm-") {
			return id
		}
	case "deepseek":
		if strings.HasPrefix(id, "deepseek-") {
			return id
		}
	case "moonshotai":
		if strings.HasPrefix(id, "kimi-") {
			return id
		}
	}
	return ""
}

func displayName(m cursorModel) string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	return m.ModelID
}

var effortOrder = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

func reasoningLevels(models []cursorModel) []string {
	present := map[string]bool{}
	for _, m := range models {
		_, effort, variant := canonicalModelID(m.ModelID)
		if variant && effort != "" && effort != "none" {
			present[effort] = true
		}
	}
	out := make([]string, 0, len(present))
	for _, effort := range effortOrder {
		if present[effort] {
			out = append(out, effort)
		}
	}
	return out
}

// resolveModel maps a canonical client id and effort onto the concrete Cursor
// model id. An explicit configured alias wins, then a native exact id, then an
// effort variant from the same family. If the exact effort is absent, the
// nearest lower available effort is chosen, then the lowest available effort.
func resolveModel(models []cursorModel, requested, effort string) string {
	requested = strings.TrimSpace(requested)
	if target, ok := snapshot().aliases()[requested]; ok {
		requested = target
	}
	known := make(map[string]struct{}, len(models))
	familyVariants := map[string]map[string]string{}
	for _, m := range models {
		known[m.ModelID] = struct{}{}
		family, level, variant := canonicalModelID(m.ModelID)
		if !variant || strings.HasSuffix(m.ModelID, "-fast") {
			continue
		}
		if familyVariants[family] == nil {
			familyVariants[family] = map[string]string{}
		}
		current := familyVariants[family][level]
		if current == "" || (!strings.Contains(current, "-thinking") && strings.Contains(m.ModelID, "-thinking")) {
			familyVariants[family][level] = m.ModelID
		}
	}

	family, _, explicitVariant := canonicalModelID(requested)
	if explicitVariant {
		if _, ok := known[requested]; ok {
			return requested
		}
	}
	variants := familyVariants[family]
	if len(variants) == 0 {
		if _, ok := known[requested]; ok {
			return requested
		}
		return requested
	}

	effort = normalizeEffort(effort)
	if target := variants[effort]; target != "" {
		return target
	}
	if effort != "" {
		index := -1
		for i, level := range effortOrder {
			if level == effort {
				index = i
				break
			}
		}
		for i := index - 1; i >= 0; i-- {
			if target := variants[effortOrder[i]]; target != "" {
				return target
			}
		}
	}
	for _, level := range []string{"medium", "high", "low", "minimal", "xhigh", "max", "none"} {
		if target := variants[level]; target != "" {
			return target
		}
	}
	return requested
}

func normalizeEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "off", "none":
		return "none"
	case "minimal", "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(strings.TrimSpace(effort))
	default:
		return ""
	}
}

// canonicalModelID strips Cursor's delivery and reasoning suffixes. The
// `thinking` marker is another spelling of the same family, not a model family
// of its own.
func canonicalModelID(id string) (family, effort string, variant bool) {
	family = strings.TrimSpace(id)
	if strings.HasSuffix(family, "-fast") {
		family = strings.TrimSuffix(family, "-fast")
		variant = true
	}
	if strings.HasSuffix(family, "-thinking") {
		family = strings.TrimSuffix(family, "-thinking")
		variant = true
	}
	levels := []string{"extra-high", "minimal", "medium", "xhigh", "high", "none", "low", "max"}
	for _, level := range levels {
		suffix := "-" + level
		if strings.HasSuffix(family, suffix) {
			family = strings.TrimSuffix(family, suffix)
			effort = level
			if effort == "extra-high" {
				effort = "xhigh"
			}
			variant = true
			break
		}
	}
	if strings.HasSuffix(family, "-thinking") {
		family = strings.TrimSuffix(family, "-thinking")
		variant = true
	}
	if strings.HasPrefix(family, "cursor-grok-") {
		family = strings.TrimPrefix(family, "cursor-")
		variant = true
	}
	for _, prefix := range []string{"claude-opus-5", "claude-fable-5", "claude-sonnet-5"} {
		if family == prefix {
			family = strings.TrimPrefix(family, "claude-")
			variant = true
			break
		}
	}
	return family, effort, variant
}
