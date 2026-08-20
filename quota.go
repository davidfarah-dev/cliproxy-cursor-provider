package main

import (
	"fmt"
	"html"
	"net/http"
	"sort"
	"strings"
	"time"
)

// The quota view. It shows, per signed-in Cursor account, the plan and
// subscription state Cursor reports, this month's counters from the account
// plane, and what this gateway itself has sent.

const quotaTimeout = 20 * time.Second

func renderQuotaPage() ([]byte, int) {
	var b strings.Builder
	b.WriteString(quotaPageHeader)

	credentials := knownCredentials()
	if len(credentials) == 0 {
		b.WriteString(`<section class="card empty"><h2>No Cursor account yet</h2>` +
			`<p>Sign in from the plugin's entry in the management panel, or set <code>access_token</code> ` +
			`in <code>plugins.configs.cursor</code> for a headless install.</p></section>`)
	}

	ids := make([]string, 0, len(credentials))
	for id := range credentials {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		b.WriteString(renderAccount(id, credentials[id]))
	}

	b.WriteString(renderGatewayUsage())
	b.WriteString(quotaPageFooter)
	return []byte(b.String()), http.StatusOK
}

func renderAccount(id string, stored storedAuth) string {
	ctx, cancel := requestContext(quotaTimeout)
	defer cancel()

	client := clientFor(stored)
	var b strings.Builder

	label := id
	if label == "configured" {
		label = "configured token"
	}
	fmt.Fprintf(&b, `<section class="card"><h2>Account <span class="mono">%s</span></h2>`, html.EscapeString(label))

	profile, err := client.profile(ctx)
	if err != nil {
		fmt.Fprintf(&b, `<p class="err">Could not read the subscription: %s</p>`, html.EscapeString(err.Error()))
	} else {
		b.WriteString(`<dl class="facts">`)
		fact(&b, "Plan", profile.plan())
		fact(&b, "Subscription", profile.SubscriptionStatus)
		fact(&b, "Billing", map[bool]string{true: "yearly", false: "monthly"}[profile.IsYearlyPlan])
		if profile.IsTeamMember {
			fact(&b, "Team member", "yes")
		}
		if profile.LastPaymentFailed {
			fact(&b, "Last payment", "FAILED")
		}
		b.WriteString(`</dl>`)
	}

	usage, err := client.usage(ctx)
	if err != nil {
		fmt.Fprintf(&b, `<p class="err">Could not read usage: %s</p>`, html.EscapeString(err.Error()))
		b.WriteString(`</section>`)
		return b.String()
	}

	if !usage.StartOfMonth.IsZero() {
		fmt.Fprintf(&b, `<p class="since">Counting since %s</p>`,
			html.EscapeString(usage.StartOfMonth.Format("2 January 2006")))
	}

	families := make([]string, 0, len(usage.Buckets))
	for family := range usage.Buckets {
		families = append(families, family)
	}
	sort.Strings(families)

	b.WriteString(`<table><thead><tr><th>Model family</th><th>Requests</th><th>Limit</th><th>Tokens</th></tr></thead><tbody>`)
	for _, family := range families {
		bucket := usage.Buckets[family]
		fmt.Fprintf(&b, `<tr><td class="mono">%s</td><td>%d</td><td>%s</td><td>%d</td></tr>`,
			html.EscapeString(family), bucket.NumRequests, limitText(bucket.MaxRequestUsage), bucket.NumTokens)
	}
	b.WriteString(`</tbody></table></section>`)
	return b.String()
}

func renderGatewayUsage() string {
	observed := gatewayUsage()
	if len(observed) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<section class="card"><h2>Sent through this gateway</h2>` +
		`<p class="since">Counted since this plugin was last loaded, so it resets on restart.</p>` +
		`<table><thead><tr><th>Model</th><th>Requests</th><th>Last used</th></tr></thead><tbody>`)
	for _, row := range observed {
		fmt.Fprintf(&b, `<tr><td class="mono">%s</td><td>%d</td><td>%s</td></tr>`,
			html.EscapeString(row.Model), row.Usage.Requests,
			html.EscapeString(row.Usage.LastUsed.Format("2006-01-02 15:04 MST")))
	}
	b.WriteString(`</tbody></table></section>`)
	return b.String()
}

// limitText renders a quota ceiling. A nil limit means the plan does not cap
// that axis, which must not be shown as a limit of zero.
func limitText(limit *int) string {
	if limit == nil {
		return "uncapped"
	}
	return fmt.Sprintf("%d", *limit)
}

func fact(b *strings.Builder, name, value string) {
	if value == "" {
		return
	}
	fmt.Fprintf(b, `<dt>%s</dt><dd>%s</dd>`, html.EscapeString(name), html.EscapeString(value))
}

const quotaPageHeader = `<!doctype html>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Cursor Quota</title>
<style>
:root{color-scheme:light dark;--bg:#fbfbfc;--fg:#16181d;--muted:#6b7280;--line:#e5e7eb;--card:#fff;--err:#b42318}
@media (prefers-color-scheme:dark){:root{--bg:#0f1115;--fg:#e8eaed;--muted:#9aa0aa;--line:#262a33;--card:#161920;--err:#ff6b6b}}
*{box-sizing:border-box}
body{margin:0;padding:2rem 1.25rem;background:var(--bg);color:var(--fg);
font:15px/1.55 ui-sans-serif,system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:60rem;margin:0 auto}
h1{font-size:1.35rem;margin:0 0 1.5rem}
h2{font-size:1rem;margin:0 0 .85rem;font-weight:600}
.card{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:1.15rem 1.25rem;margin-bottom:1.1rem}
.mono{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.9em}
.facts{display:grid;grid-template-columns:auto 1fr;gap:.35rem 1rem;margin:0 0 1rem}
.facts dt{color:var(--muted)}
.facts dd{margin:0}
.since{color:var(--muted);font-size:.87rem;margin:0 0 .8rem}
.err{color:var(--err);margin:.3rem 0}
table{width:100%;border-collapse:collapse;overflow-x:auto;display:block}
th,td{text-align:left;padding:.45rem .6rem;border-bottom:1px solid var(--line);white-space:nowrap}
th{color:var(--muted);font-weight:500;font-size:.85rem}
tbody tr:last-child td{border-bottom:none}
.empty p{color:var(--muted);margin:0}
code{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.88em}
</style>
<main>
<h1>Cursor Quota</h1>
`

const quotaPageFooter = `</main>
`
