package main

import (
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// This plugin observes the host's own usage records so the quota view can show
// what this gateway spent, next to what Cursor reports for the account. The two
// answer different questions: the host knows what it sent, the account plane
// knows what Cursor counted.

type modelUsage struct {
	Requests     int
	Failures     int
	InputTokens  int64
	OutputTokens int64
	LastUsed     time.Time
}

// add folds one host usage record into a model's running totals.
func (u *modelUsage) add(record pluginapi.UsageRecord) {
	u.Requests++
	if record.Failed {
		u.Failures++
	}
	u.InputTokens += record.Detail.InputTokens
	u.OutputTokens += record.Detail.OutputTokens

	u.LastUsed = time.Now().UTC()
	if !record.RequestedAt.IsZero() {
		u.LastUsed = record.RequestedAt.UTC()
	}
}

var (
	usageMu    sync.Mutex
	usageTotal = map[string]*modelUsage{}
)

func recordUsage(body []byte) {
	// The host sends the record as the request body itself, not wrapped in a
	// field. Decoding it as a wrapper yields a zero record every time, which is
	// what kept this table empty.
	var record pluginapi.UsageRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return
	}
	// A usage plugin is a global sink: it receives every record the gateway
	// publishes, for every provider it serves. This page speaks for one
	// account's Cursor traffic, so anything else is somebody else's number.
	if record.Provider != pluginID {
		return
	}
	if record.Model == "" {
		return
	}

	usageMu.Lock()
	defer usageMu.Unlock()

	entry := usageTotal[record.Model]
	if entry == nil {
		entry = &modelUsage{}
		usageTotal[record.Model] = entry
	}
	entry.add(record)
}

// gatewayUsage returns the observed totals, most recently used first.
func gatewayUsage() []struct {
	Model string
	Usage modelUsage
} {
	usageMu.Lock()
	defer usageMu.Unlock()

	out := make([]struct {
		Model string
		Usage modelUsage
	}, 0, len(usageTotal))
	for model, entry := range usageTotal {
		out = append(out, struct {
			Model string
			Usage modelUsage
		}{model, *entry})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Usage.LastUsed.After(out[j].Usage.LastUsed) })
	return out
}

// ---------- credential registry ----------
//
// The management API is not handed auth records, so the quota view reads the
// credentials this plugin has actually been asked to use. A credential enters
// the registry when the host resolves models for it or routes a request to it.

var (
	seenMu   sync.RWMutex
	seenAuth = map[string]storedAuth{}
)

func rememberCredential(stored storedAuth) {
	if stored.AccessToken == "" {
		return
	}
	key := stored.AuthID
	if key == "" {
		key = "configured"
	}
	seenMu.Lock()
	seenAuth[key] = stored
	seenMu.Unlock()
}

func replaceConfiguredCredential(configured storedAuth, ok bool) {
	seenMu.Lock()
	if ok && configured.AccessToken != "" {
		seenAuth[configuredAuthID] = configured
	} else {
		delete(seenAuth, configuredAuthID)
	}
	seenMu.Unlock()
}

func clearKnownCredentials() {
	seenMu.Lock()
	seenAuth = map[string]storedAuth{}
	seenMu.Unlock()
}

func knownCredentials() map[string]storedAuth {
	seenMu.RLock()
	out := make(map[string]storedAuth, len(seenAuth))
	for k, v := range seenAuth {
		out[k] = v
	}
	seenMu.RUnlock()
	// The active configuration is authoritative for the stable configured key.
	// Never let a remembered pre-rotation token override it.
	if configured, ok := snapshot().credential(); ok {
		out[configuredAuthID] = configured
	} else {
		delete(out, configuredAuthID)
	}
	return out
}
