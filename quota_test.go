package main

import (
	"strings"
	"testing"
)

func TestThousands(t *testing.T) {
	for _, tc := range []struct {
		in   int64
		want string
	}{
		{0, "0"}, {7, "7"}, {999, "999"}, {1000, "1,000"},
		{22216920, "22,216,920"}, {1000000, "1,000,000"}, {-5, "-5"},
	} {
		if got := thousands(tc.in); got != tc.want {
			t.Errorf("thousands(%d) = %q; want %q", tc.in, got, tc.want)
		}
	}
}

// Cursor reports fractional cents and they accumulate over a billing period, so
// the page must not floor them into nothing.
func TestDollars(t *testing.T) {
	for _, tc := range []struct {
		in   float64
		want string
	}{
		{0, "$0.00"}, {5.0342, "$0.05"}, {1197.80285, "$11.98"}, {100, "$1.00"},
	} {
		if got := dollars(tc.in); got != tc.want {
			t.Errorf("dollars(%v) = %q; want %q", tc.in, got, tc.want)
		}
	}
}

// Every value on the quota page comes from a remote server. A model name is
// server-controlled, so it must not be able to close a tag.
func TestQuotaPageEscapesServerValues(t *testing.T) {
	var b strings.Builder
	fact(&b, "Plan", `</dd><script>alert(1)</script>`)
	out := b.String()
	if strings.Contains(out, "<script>") {
		t.Errorf("fact() emitted a live tag from a server value: %s", out)
	}
	if !strings.Contains(out, "&lt;script&gt;") {
		t.Errorf("fact() did not escape the value: %s", out)
	}

	// An empty fact is omitted rather than rendered as a blank row.
	var empty strings.Builder
	fact(&empty, "Plan", "")
	if empty.Len() != 0 {
		t.Errorf("fact() rendered an empty value: %q", empty.String())
	}
}

// With no credential the page must say so plainly rather than render an empty
// shell that reads as "nothing is being spent".
func TestQuotaPageWithNoAccount(t *testing.T) {
	t.Cleanup(func() { current = config{}; seenAuth = map[string]storedAuth{} })
	current = config{}
	seenAuth = map[string]storedAuth{}

	page, status := renderQuotaPage()
	if status != 200 {
		t.Errorf("status = %d; want 200", status)
	}
	body := string(page)
	if !strings.Contains(body, "No Cursor account yet") {
		t.Error("page does not say there is no account")
	}
	if !strings.Contains(body, "<title>Cursor Quota</title>") {
		t.Error("page lost its title")
	}
}
