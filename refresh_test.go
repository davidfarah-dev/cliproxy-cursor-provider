package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func refreshReply(body string, seen *http.Request, sent *map[string]string) *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		*seen = *r
		_ = json.NewDecoder(r.Body).Decode(sent)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

// Cursor's client refreshes a session that came back without a new refresh
// token with the new access token. Keeping the old one lets it expire.
func TestRefreshWithoutRotationAdoptsTheNewAccessToken(t *testing.T) {
	var seen http.Request
	var sent map[string]string
	got, err := refreshAccessToken(context.Background(),
		refreshReply(`{"access_token":"new-access"}`, &seen, &sent),
		storedAuth{AccessToken: "old", RefreshToken: "old-refresh"})
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "new-access" || got.RefreshToken != "new-access" {
		t.Fatalf("access=%q refresh=%q, want both new-access", got.AccessToken, got.RefreshToken)
	}
	if sent["refresh_token"] != "old-refresh" || sent["grant_type"] != "refresh_token" {
		t.Fatalf("sent %v", sent)
	}
	if seen.Header.Get("x-cursor-client-version") != clientVersion() {
		t.Fatalf("refresh sent client version %q", seen.Header.Get("x-cursor-client-version"))
	}
	if at, err := time.Parse(time.RFC3339, got.LastRefresh); err != nil || time.Since(at) > time.Minute {
		t.Fatalf("last_refresh=%q err=%v", got.LastRefresh, err)
	}
}

func TestRefreshKeepsARotatedRefreshToken(t *testing.T) {
	var seen http.Request
	var sent map[string]string
	got, err := refreshAccessToken(context.Background(),
		refreshReply(`{"access_token":"a2","refresh_token":"r2"}`, &seen, &sent),
		storedAuth{AccessToken: "a1", RefreshToken: "r1"})
	if err != nil || got.RefreshToken != "r2" {
		t.Fatalf("refresh=%q err=%v", got.RefreshToken, err)
	}
}

// The gateway classes a credential carrying an api_key attribute as a static
// key and never refreshes it, unless the record says otherwise.
func TestAuthRecordIsRefreshable(t *testing.T) {
	signedIn, err := authData(storedAuth{AccessToken: "a", RefreshToken: "r", AuthID: "acct", LastRefresh: "2026-12-22T10:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if signedIn.Attributes["auth_kind"] != "oauth" {
		t.Fatalf("auth_kind=%q", signedIn.Attributes["auth_kind"])
	}
	if signedIn.Metadata["refresh_interval_seconds"] != int(refreshInterval/time.Second) {
		t.Fatalf("refresh_interval_seconds=%v", signedIn.Metadata["refresh_interval_seconds"])
	}
	if signedIn.Metadata["last_refresh"] != "2026-12-22T10:00:00Z" {
		t.Fatalf("last_refresh=%v", signedIn.Metadata["last_refresh"])
	}

	configured, err := authData(storedAuth{AccessToken: "a", AuthID: "acct"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := configured.Metadata["refresh_interval_seconds"]; ok || configured.Attributes["auth_kind"] != "" {
		t.Fatal("a configured token cannot be refreshed and must not ask for it")
	}
}

func TestClientVersionOverride(t *testing.T) {
	mu.Lock()
	previous := current
	current = config{ClientVersion: " 9.9.9 "}
	mu.Unlock()
	defer func() { mu.Lock(); current = previous; mu.Unlock() }()

	if clientVersion() != "9.9.9" || userAgent() != "Cursor/9.9.9" {
		t.Fatalf("version=%q agent=%q", clientVersion(), userAgent())
	}
	req, err := newCursorClient("t", "m", "", time.Second).newRequest(context.Background(), agentEndpoint, "x/Y", "application/json", strings.NewReader("{}"), "")
	if err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("x-cursor-client-version"); got != "9.9.9" {
		t.Fatalf("request sent client version %q", got)
	}
}
