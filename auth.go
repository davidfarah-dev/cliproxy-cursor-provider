package main

// The Cursor login flow, as Cursor's own client performs it.
//
// It is a PKCE-shaped device flow: the plugin mints a verifier, derives a
// challenge, and hands the host a cursor.com URL. The person completes the
// login in a browser; meanwhile the host polls, and the poll endpoint returns
// the tokens once the browser side finishes.
//
// Everything here was read out of Cursor's own bundle rather than guessed. The
// two details a naive PKCE port gets wrong are marked at their site.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// websiteEndpoint hosts the browser-facing login page.
	websiteEndpoint = "https://cursor.com"

	// refreshInterval keeps a session, which runs about 60 days, well clear of
	// expiry without polling the account plane hard.
	refreshInterval = 24 * time.Hour

	// loginExpiry bounds one login attempt.
	loginExpiry = 10 * time.Minute
)

// storedAuth is what this plugin persists in a host auth record. The type field
// is what authParse matches on, so the host can hand a file to the right plugin.
type storedAuth struct {
	Type         string `json:"type"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AuthID       string `json:"auth_id,omitempty"`
	// MachineID and MacMachineID are this installation's device identity. They
	// are minted at login and then held stable: the backend expects a given
	// account to keep presenting the same device.
	MachineID    string `json:"machine_id"`
	MacMachineID string `json:"mac_machine_id"`
	// LastRefresh is when the tokens were last issued, RFC 3339. The host reads
	// it to schedule the next refresh across restarts.
	LastRefresh string `json:"last_refresh,omitempty"`
}

// loginState is the opaque state the host carries between start and poll.
//
// It is self-contained, so a poll still works after the plugin is reloaded, and
// it is *small*, because the host caps the state it will carry at
// maxLoginStateLength characters and rejects the whole login before it starts
// if the plugin hands back more. That budget is why the device identity is
// derived from the verifier rather than stored alongside it: two 64-character
// ids do not fit, and they do not need to, since they only have to be stable
// for the life of one login and unique across logins.
type loginState struct {
	// UUID is the login attempt Cursor knows about.
	UUID string
	// Verifier is the PKCE verifier, already base64url encoded.
	Verifier string
}

// maxLoginStateLength mirrors the host's own cap (ValidateOAuthState in
// CLIProxyAPI). Encoding is checked against it in tests, because exceeding it
// fails the login at the host with a message that says nothing about length.
const maxLoginStateLength = 128

// encode packs the state into the character set the host accepts: base64url
// with no padding is exactly [A-Za-z0-9_-], which passes its validator.
//
// The two fields are packed as raw bytes rather than marshalled as JSON: the
// JSON form of the same two values encodes to more than the host will carry.
func (s loginState) encode() string {
	uuidBytes, err := parseUUID(s.UUID)
	if err != nil {
		return ""
	}
	verifierBytes, err := base64.RawURLEncoding.DecodeString(s.Verifier)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(append(uuidBytes, verifierBytes...))
}

func decodeLoginState(encoded string) (loginState, error) {
	var s loginState
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return s, fmt.Errorf("login state is not decodable: %w", err)
	}
	if len(raw) <= 16 {
		return s, fmt.Errorf("login state is incomplete")
	}
	s.UUID = formatUUID(raw[:16])
	s.Verifier = base64.RawURLEncoding.EncodeToString(raw[16:])
	return s, nil
}

// machineID and macMachineID are the device identity this login binds the
// account to. They are derived from the verifier, which is unique per login and
// never leaves this plugin, so they are stable across a reload without being
// carried in the state.
func (s loginState) machineID() string    { return deriveDeviceID("machine", s.Verifier) }
func (s loginState) macMachineID() string { return deriveDeviceID("mac-machine", s.Verifier) }

func deriveDeviceID(purpose, verifier string) string {
	sum := sha256.Sum256([]byte(purpose + ":" + verifier))
	return hex.EncodeToString(sum[:])
}

// startLogin mints a login attempt and returns the URL a person must open.
func startLogin() (url string, state loginState, err error) {
	verifierBytes := make([]byte, 32)
	if _, err := rand.Read(verifierBytes); err != nil {
		return "", state, fmt.Errorf("generate verifier: %w", err)
	}
	// Unpadded base64url throughout: Cursor's base64URLEncode passes
	// padded=false, urlSafe=true.
	verifier := base64.RawURLEncoding.EncodeToString(verifierBytes)

	// The challenge is SHA-256 of the *encoded verifier string*, not of the
	// random bytes it came from. Hashing the raw bytes yields a challenge the
	// login page accepts and the poll endpoint then never matches.
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	state = loginState{UUID: newUUID(), Verifier: verifier}

	return fmt.Sprintf(
		"%s/loginDeepControl?challenge=%s&uuid=%s&mode=login&supportsSelectedTeamLogin=true",
		websiteEndpoint, challenge, state.UUID,
	), state, nil
}

// pollStatus is the outcome of one poll of a pending login.
type pollStatus int

const (
	loginPending pollStatus = iota
	loginComplete
	loginDenied
)

// pollLogin asks the backend whether the browser side has finished.
func pollLogin(ctx context.Context, client *http.Client, state loginState) (pollStatus, storedAuth, error) {
	var auth storedAuth

	endpoint := fmt.Sprintf("%s/auth/poll?uuid=%s&verifier=%s",
		apiEndpoint, url.QueryEscape(state.UUID), url.QueryEscape(state.Verifier))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return loginPending, auth, err
	}
	req.Header.Set("x-cursor-client-version", clientVersion())
	req.Header.Set("x-cursor-client-type", "ide")
	req.Header.Set("user-agent", userAgent())

	resp, err := client.Do(req)
	if err != nil {
		return loginPending, auth, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotFound:
		// Nobody has completed the browser side yet. Not an error.
		return loginPending, auth, nil
	case http.StatusForbidden:
		return loginDenied, auth, fmt.Errorf("login refused by the account's sign-in policy")
	case http.StatusOK:
	default:
		return loginPending, auth, fmt.Errorf("poll: HTTP %d", resp.StatusCode)
	}

	var body struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		AuthID       string `json:"authId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return loginPending, auth, fmt.Errorf("decode poll response: %w", err)
	}
	if body.AccessToken == "" {
		// A 200 without tokens means the flow is still in progress.
		return loginPending, auth, nil
	}

	return loginComplete, storedAuth{
		Type:         pluginID,
		AccessToken:  body.AccessToken,
		RefreshToken: body.RefreshToken,
		AuthID:       body.AuthID,
		MachineID:    state.machineID(),
		MacMachineID: state.macMachineID(),
		LastRefresh:  time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// refreshAccessToken exchanges the refresh token for a fresh access token.
func refreshAccessToken(ctx context.Context, client *http.Client, auth storedAuth) (storedAuth, error) {
	if auth.RefreshToken == "" {
		return auth, fmt.Errorf("auth record has no refresh token")
	}

	payload, err := json.Marshal(map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": auth.RefreshToken,
	})
	if err != nil {
		return auth, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiEndpoint+"/oauth/token", strings.NewReader(string(payload)))
	if err != nil {
		return auth, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-cursor-client-version", clientVersion())
	req.Header.Set("x-cursor-client-type", "ide")
	req.Header.Set("user-agent", userAgent())

	resp, err := client.Do(req)
	if err != nil {
		return auth, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return auth, fmt.Errorf("refresh: HTTP %d", resp.StatusCode)
	}

	var body struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ShouldLogout bool   `json:"shouldLogout"`
		Error        string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return auth, fmt.Errorf("decode refresh response: %w", err)
	}
	if body.ShouldLogout {
		return auth, fmt.Errorf("the account was signed out upstream: %s", body.Error)
	}
	if body.AccessToken == "" {
		return auth, fmt.Errorf("refresh returned no access token")
	}

	refreshed := auth
	refreshed.AccessToken = body.AccessToken
	// The backend does not always send a refresh token. Cursor's client then
	// refreshes with the new access token; the old one expires with its session.
	refreshed.RefreshToken = body.RefreshToken
	if refreshed.RefreshToken == "" {
		refreshed.RefreshToken = body.AccessToken
	}
	refreshed.LastRefresh = time.Now().UTC().Format(time.RFC3339)
	return refreshed, nil
}

// newDeviceID mints a device identifier in the shape Cursor uses: 32 random
// bytes, lowercase hex.
func newDeviceID() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("cursor: entropy source failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}
