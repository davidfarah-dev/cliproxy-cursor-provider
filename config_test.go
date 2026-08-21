package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// reconfigureBody builds the request the host actually sends with
// plugin.reconfigure: the plugin's YAML block from config.yaml, base64-encoded
// under config_yaml. Captured from a running CLIProxyAPI v7.2.137.
func reconfigureBody(yamlBlock string) []byte {
	body, _ := json.Marshal(map[string]string{
		"config_yaml": base64.StdEncoding.EncodeToString([]byte(yamlBlock)),
	})
	return body
}

func TestApplyConfigReadsHostYAML(t *testing.T) {
	t.Cleanup(func() { current = config{} })

	// Byte-for-byte the shape config.yaml produces, including the keys the host
	// adds and this plugin does not own.
	if err := applyConfig(reconfigureBody(`enabled: true
priority: 1
access_token: "eyJhbGciOiJIUzI1NiJ9.test.signature"
machine_id: "6bd09ad4a61cc21168a1aa1ee1b20fe8d"
mac_machine_id: "a6b9b0e9caf28377b69fcb41f95332d0"
timeout_seconds: 900
`)); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}

	got := snapshot()
	if got.AccessToken != "eyJhbGciOiJIUzI1NiJ9.test.signature" {
		t.Errorf("access_token = %q; the host's config_yaml was not parsed", got.AccessToken)
	}
	if got.MachineID != "6bd09ad4a61cc21168a1aa1ee1b20fe8d" {
		t.Errorf("machine_id = %q", got.MachineID)
	}
	if got.MacMachineID != "a6b9b0e9caf28377b69fcb41f95332d0" {
		t.Errorf("mac_machine_id = %q", got.MacMachineID)
	}
	if got.timeout().Seconds() != 900 {
		t.Errorf("timeout = %v; want 900s", got.timeout())
	}
	if got.credentialPriority() != defaultCredentialPriority {
		t.Errorf("credential priority = %d; want fallback tier %d", got.credentialPriority(), defaultCredentialPriority)
	}
}

// A reconfigure the plugin cannot read must say so rather than quietly leaving
// the plugin with no credential, which is how the empty model list hid.
func TestApplyConfigRefusesUnreadable(t *testing.T) {
	t.Cleanup(func() { current = config{} })

	for _, tc := range []struct{ name, body string }{
		{"not json", "this is not json"},
		{"no config_yaml", `{"config":{"access_token":"x"}}`},
		{"config_yaml not yaml", `{"config_yaml":"` +
			base64.StdEncoding.EncodeToString([]byte("\tnot: [valid")) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := applyConfig([]byte(tc.body)); err == nil {
				t.Fatal("applyConfig accepted an unreadable reconfigure")
			}
			if snapshot().AccessToken != "" {
				t.Fatal("a rejected reconfigure still changed the credential")
			}
		})
	}
}

// The default timeout applies only when the host supplies none.
func TestTimeoutDefault(t *testing.T) {
	if got := (config{}).timeout(); got != defaultTimeout {
		t.Errorf("unset timeout = %v; want %v", got, defaultTimeout)
	}
	if got := (config{Timeout: 30}).timeout().Seconds(); got != 30 {
		t.Errorf("timeout = %v; want 30", got)
	}
	if got := (config{}).credentialPriority(); got != defaultCredentialPriority {
		t.Errorf("unset credential priority = %d; want %d", got, defaultCredentialPriority)
	}
	if got := (config{CredentialPriority: -250}).credentialPriority(); got != -250 {
		t.Errorf("credential priority override = %d; want -250", got)
	}
}

// Explicit aliases remain available for exceptional renames, while ordinary
// reasoning variants are discovered automatically from Cursor's catalog.
func TestConfigAliases(t *testing.T) {
	t.Cleanup(func() { current = config{} })

	if err := applyConfig(reconfigureBody(
		"model_aliases: \"legacy-opus=claude-opus-5-thinking-high\"\n",
	)); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}

	got := snapshot().aliases()
	if got["legacy-opus"] != "claude-opus-5-thinking-high" {
		t.Errorf("legacy-opus -> %q", got["legacy-opus"])
	}
	models := []cursorModel{{ModelID: "claude-opus-5-thinking-high"}}
	if got := resolveModel(models, "legacy-opus", "high"); got != "claude-opus-5-thinking-high" {
		t.Errorf("resolveModel(alias) = %q", got)
	}
	if got := resolveModel(models, "composer-2.5", "high"); got != "composer-2.5" {
		t.Errorf("resolveModel(non-alias) = %q", got)
	}
}

func TestRequestContextForTurnCancelsUntilDetached(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel, _ := requestContextForTurn(parent, time.Minute)
	cancelParent()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("downstream cancellation did not reach Cursor turn")
	}
	cancel()
}

func TestRequestContextForTurnSurvivesAfterDetach(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel, detach := requestContextForTurn(parent, time.Minute)
	detach()
	cancelParent()
	select {
	case <-ctx.Done():
		t.Fatal("detached tool continuation was cancelled with the first HTTP request")
	case <-time.After(25 * time.Millisecond):
	}
	cancel()
}

func TestClientForReusesExactCredentialAndReplacesChangedInputs(t *testing.T) {
	clearCursorClients()
	t.Cleanup(clearCursorClients)
	t.Cleanup(func() {
		mu.Lock()
		current = config{}
		mu.Unlock()
	})

	mu.Lock()
	current = config{Timeout: 30}
	mu.Unlock()
	stored := storedAuth{AccessToken: "token-a", MachineID: "machine", MacMachineID: "mac"}
	first := clientFor(stored)
	if second := clientFor(stored); second != first {
		t.Fatal("same credential rebuilt its client; model catalog cache would never be reused")
	}
	if changed := clientFor(storedAuth{AccessToken: "token-b", MachineID: "machine", MacMachineID: "mac"}); changed == first {
		t.Fatal("changed token reused the old credential client")
	}
	if changed := clientFor(storedAuth{AccessToken: "token-a", MachineID: "other", MacMachineID: "mac"}); changed == first {
		t.Fatal("changed device identity reused the old client")
	}

	mu.Lock()
	current.Timeout = 31
	mu.Unlock()
	if changed := clientFor(stored); changed == first || changed.http.Timeout != 31*time.Second {
		t.Fatalf("timeout change did not replace client: same=%t timeout=%v", changed == first, changed.http.Timeout)
	}
}

func TestConfiguredCredentialRotationReplacesRememberedValue(t *testing.T) {
	clearKnownCredentials()
	t.Cleanup(clearKnownCredentials)
	t.Cleanup(func() {
		mu.Lock()
		current = config{}
		mu.Unlock()
	})

	if err := applyConfig(reconfigureBody("access_token: token-a\nmachine_id: machine-a\nmac_machine_id: mac-a\n")); err != nil {
		t.Fatal(err)
	}
	rememberCredential(storedAuth{AccessToken: "token-a", MachineID: "machine-a", MacMachineID: "mac-a"})
	if err := applyConfig(reconfigureBody("access_token: token-b\nmachine_id: machine-b\nmac_machine_id: mac-b\n")); err != nil {
		t.Fatal(err)
	}
	got := knownCredentials()[configuredAuthID]
	if got.AccessToken != "token-b" || got.MachineID != "machine-b" || got.MacMachineID != "mac-b" {
		t.Fatalf("configured rotation retained stale credential: %+v", got)
	}

	endpoint, err := loopbackEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, endpoint.baseURL()+"/models", nil)
	req.Header.Set("Authorization", "Bearer "+endpoint.keyFor(configuredAuthID))
	selected, err := endpoint.credentialFor(req)
	if err != nil {
		t.Fatal(err)
	}
	if selected.AccessToken != "token-b" || selected.MachineID != "machine-b" {
		t.Fatalf("loopback selected stale configured credential: %+v", selected)
	}
}

func TestApplyConfigClearsClientPool(t *testing.T) {
	clearCursorClients()
	t.Cleanup(clearCursorClients)
	stored := storedAuth{AccessToken: "token", MachineID: "machine", MacMachineID: "mac"}
	first := clientFor(stored)
	if err := applyConfig(reconfigureBody("timeout_seconds: 45\n")); err != nil {
		t.Fatal(err)
	}
	if second := clientFor(stored); second == first {
		t.Fatal("reconfigure retained a client built from stale settings")
	}
}

// A login URL must carry a challenge derived from the verifier the poll will
// present, or the flow completes in the browser and never resolves here.
func TestLoginChallengeMatchesVerifier(t *testing.T) {
	url, state, err := startLogin()
	if err != nil {
		t.Fatalf("startLogin: %v", err)
	}
	if !strings.Contains(url, "cursor.com/loginDeepControl") {
		t.Errorf("login URL is not the Cursor login page: %s", url)
	}
	if !strings.Contains(url, "uuid="+state.UUID) {
		t.Error("login URL does not carry the uuid the poll will use")
	}

	// Cursor hashes the encoded verifier string, not the bytes behind it.
	sum := sha256.Sum256([]byte(state.Verifier))
	want := "challenge=" + base64.RawURLEncoding.EncodeToString(sum[:])
	if !strings.Contains(url, want) {
		t.Errorf("challenge is not SHA-256 of the encoded verifier\n url  = %s\n want = %s", url, want)
	}

	// The state must survive a round trip, since the host hands it back to a
	// process that may have reloaded in between.
	back, err := decodeLoginState(state.encode())
	if err != nil {
		t.Fatalf("decodeLoginState: %v", err)
	}
	if back.Verifier != state.Verifier || back.UUID != state.UUID {
		t.Error("login state did not survive the round trip")
	}
	if back.machineID() == "" || back.machineID() == back.macMachineID() {
		t.Error("login must mint two distinct device ids")
	}
	if back.machineID() != state.machineID() {
		t.Error("device identity must be stable across the round trip, or the account binds to one device at start and a different one at poll")
	}

	// The host refuses the whole login before it starts if the state it is
	// asked to carry is longer than its own cap or uses a character outside
	// [A-Za-z0-9-_.], and the message it returns says only "invalid oauth
	// state". Both properties are checked here because neither is visible from
	// this side at runtime.
	encoded := state.encode()
	if len(encoded) > maxLoginStateLength {
		t.Errorf("encoded state is %d characters, over the host's cap of %d", len(encoded), maxLoginStateLength)
	}
	for _, r := range encoded {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			t.Fatalf("encoded state contains %q, which the host rejects", r)
		}
	}
}

// A marker auth file names the provider but carries no tokens. The credential
// then has to come from config, or the auth serves nothing and the host reports
// "no auth available" for models it just listed.
func TestResolveCredentialFallsBackToConfig(t *testing.T) {
	t.Cleanup(func() { current = config{} })

	marker := []byte(`{"type":"cursor"}`)

	if _, err := resolveCredential(marker); err == nil {
		t.Fatal("a marker file with no configured token must refuse, not return an empty credential")
	}

	if err := applyConfig(reconfigureBody("access_token: \"configured-token\"\n")); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
	got, err := resolveCredential(marker)
	if err != nil {
		t.Fatalf("resolveCredential: %v", err)
	}
	if got.AccessToken != "configured-token" {
		t.Errorf("access token = %q; want the configured one", got.AccessToken)
	}

	// A signed-in record carries its own token and must win over config.
	signedIn := []byte(`{"type":"cursor","access_token":"signed-in-token","refresh_token":"r"}`)
	got, err = resolveCredential(signedIn)
	if err != nil {
		t.Fatalf("resolveCredential: %v", err)
	}
	if got.AccessToken != "signed-in-token" {
		t.Errorf("access token = %q; a signed-in record must take precedence over config", got.AccessToken)
	}
}
