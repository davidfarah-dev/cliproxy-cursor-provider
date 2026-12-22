package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// defaultTimeout bounds one turn. Agent turns are long; this is not a connect
// timeout.
const (
	defaultTimeout            = 600 * time.Second
	defaultCredentialPriority = -100
)

// errNoCredential is returned wherever a credential is required and absent.
var errNoCredential = errors.New("no Cursor credential: sign in from the management panel, or set access_token")

// config holds the plugin-owned fields from plugins.configs.cursor. The host
// hands them over as YAML, so the tags are yaml tags.
type config struct {
	// AccessToken is an optional credential for headless setups that cannot run
	// a browser login. Signing in is the normal path and takes precedence.
	AccessToken        string `yaml:"access_token"`
	MachineID          string `yaml:"machine_id"`
	MacMachineID       string `yaml:"mac_machine_id"`
	Timeout            int    `yaml:"timeout_seconds"`
	CredentialPriority int    `yaml:"credential_priority"`
	// ModelAliases registers extra ids this account can serve, so a request for
	// an id another provider also offers can be routed to either. Written as
	// "alias=cursor-model" pairs, comma separated.
	ModelAliases string `yaml:"model_aliases"`
	// ClientVersion overrides the Cursor build this client presents itself as,
	// so a retired version can be replaced without a new plugin build.
	ClientVersion string `yaml:"client_version"`
}

// timeout is the configured per-turn bound, or the default when unset.
func (c config) timeout() time.Duration {
	if c.Timeout <= 0 {
		return defaultTimeout
	}
	return time.Duration(c.Timeout) * time.Second
}

// credentialPriority keeps Cursor below paid first-party provider subscriptions
// while leaving it eligible as a real fallback. Zero means unset because CPA's
// default tier is zero; operators who deliberately want that tier can set a
// positive or negative override instead.
func (c config) credentialPriority() int {
	if c.CredentialPriority == 0 {
		return defaultCredentialPriority
	}
	return c.CredentialPriority
}

// aliases parses the alias config into alias -> cursor model id.
func (c config) aliases() map[string]string {
	out := map[string]string{}
	for _, pair := range strings.Split(c.ModelAliases, ",") {
		alias, target, ok := strings.Cut(strings.TrimSpace(pair), "=")
		alias, target = strings.TrimSpace(alias), strings.TrimSpace(target)
		if !ok || alias == "" || target == "" {
			continue
		}
		out[alias] = target
	}
	return out
}

// credential returns the configured credential, if there is one.
func (c config) credential() (storedAuth, bool) {
	if c.AccessToken == "" {
		return storedAuth{}, false
	}
	return storedAuth{
		Type:         pluginID,
		AccessToken:  c.AccessToken,
		MachineID:    c.MachineID,
		MacMachineID: c.MacMachineID,
	}, true
}

var (
	mu      sync.RWMutex
	current config
)

func snapshot() config {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

// applyConfig adopts the settings the host sends with plugin.reconfigure.
//
// The host does not send a JSON object. It sends the plugin's own YAML block
// from config.yaml, base64-encoded, under config_yaml; a []byte field decodes
// that base64 for us. Reading it any other way leaves the plugin with no
// settings at all, which is exactly what it did until this was measured against
// a running host.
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
	current = cfg
	mu.Unlock()
	replaceConfiguredCredential(cfg.credential())
	clearCursorClients()
	return nil
}

// resolveCredential picks the credential that serves a call.
//
// The host passes the auth record its scheduler selected. That record carries
// its own tokens when it came from a sign-in, and carries none when it is the
// marker file a headless install drops in to name the provider; in that case
// the configured token is the credential. With neither, this refuses rather
// than issuing a request that cannot be authenticated.
func resolveCredential(storageJSON []byte) (storedAuth, error) {
	if stored, err := decodeStoredAuth(storageJSON); err == nil && stored.AccessToken != "" {
		return stored, nil
	}
	if configured, ok := snapshot().credential(); ok {
		return configured, nil
	}
	return storedAuth{}, errNoCredential
}

var (
	clientMu   sync.Mutex
	clientPool = map[string]*cursorClient{}
)

// clientFor reuses one protocol client per exact credential/device/timeout
// tuple. Its GetUsableModels result is cached on that client, so rebuilding a
// client per request would silently turn the cache into a no-op and add a
// catalog round trip before every inference.
func clientFor(stored storedAuth) *cursorClient {
	timeout := snapshot().timeout()
	key := cursorClientKey(stored, timeout)
	clientMu.Lock()
	defer clientMu.Unlock()
	if client := clientPool[key]; client != nil {
		return client
	}
	client := newCursorClient(stored.AccessToken, stored.MachineID, stored.MacMachineID, timeout)
	clientPool[key] = client
	return client
}

func cursorClientKey(stored storedAuth, timeout time.Duration) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		stored.AccessToken, stored.MachineID, stored.MacMachineID, timeout.String(),
	}, "\x00")))
	return hex.EncodeToString(sum[:])
}

func clearCursorClients() {
	clientMu.Lock()
	clientPool = map[string]*cursorClient{}
	clientMu.Unlock()
}

// httpClient is the plain client used for the account plane, where no Cursor
// request framing is involved.
func httpClient() *http.Client {
	return &http.Client{Timeout: 60 * time.Second}
}

func requestContext(d time.Duration) (context.Context, context.CancelFunc) {
	return requestContextFrom(context.Background(), d)
}

func requestContextFrom(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, d)
}

// requestContextForTurn propagates downstream cancellation until detach is
// called. Detaching is reserved for a successfully delivered tool call whose
// live Cursor stream must survive into the following HTTP request.
func requestContextForTurn(parent context.Context, d time.Duration) (context.Context, context.CancelFunc, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	stop := context.AfterFunc(parent, cancel)
	var once sync.Once
	detach := func() { once.Do(func() { stop() }) }
	return ctx, func() {
		detach()
		cancel()
	}, detach
}
