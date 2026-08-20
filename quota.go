package main

import (
	"fmt"
	"html"
	"net/http"
	"sort"
	"strconv"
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

	// Name the account by its own email where the backend will tell us, rather
	// than by the opaque id the host filed it under.
	label := id
	if label == "configured" {
		label = "configured token"
	}
	if who, err := client.identity(ctx); err == nil && who.Email != "" {
		label = who.Email
	}
	fmt.Fprintf(&b, `<section class="card"><h2>%s</h2>`, html.EscapeString(label))

	b.WriteString(`<dl class="facts">`)

	// The plan name comes from GetPlanInfo, which names the tier the way
	// Cursor's own dashboard does. The Stripe profile is read for what that one
	// does not carry, and stands in for the name if the plan read came back
	// without one.
	profile, profileErr := client.profile(ctx)
	allowance, allowanceErr := client.allowance(ctx)

	planName := allowance.PlanName
	if planName == "" && profileErr == nil {
		planName = profile.plan()
	}
	if planName != "" {
		fact(&b, "Plan", planName+parenthesised(allowance.Price))
	}

	if allowanceErr != nil {
		fmt.Fprintf(&b, `<dt>Included usage</dt><dd class="err">unreadable: %s</dd>`,
			html.EscapeString(allowanceErr.Error()))
	} else {
		if allowance.LimitCents > 0 {
			fact(&b, "Included usage", fmt.Sprintf("%s of %s used (%.1f%%), %s left",
				dollars(allowance.UsedCents), dollars(allowance.LimitCents),
				allowance.UsedPercent(), dollars(allowance.Remaining())))
		}
		if !allowance.CycleEnd.IsZero() {
			fact(&b, "Allowance resets", allowance.CycleEnd.Format("2 Jan 2006 15:04 MST"))
		}
	}

	if profileErr != nil {
		fmt.Fprintf(&b, `<dt>Subscription</dt><dd class="err">unreadable: %s</dd>`,
			html.EscapeString(profileErr.Error()))
	} else {
		fact(&b, "Subscription", profile.SubscriptionStatus)
		fact(&b, "Billing", map[bool]string{true: "yearly", false: "monthly"}[profile.IsYearlyPlan])
		if profile.IsTeamMember {
			fact(&b, "Team member", "yes")
		}
		if profile.LastPaymentFailed {
			fact(&b, "Last payment", "FAILED")
		}
	}
	if limit, err := client.spendLimit(ctx); err == nil {
		switch {
		case limit.HardLimitDollars != nil:
			fact(&b, "Usage-based spend", fmt.Sprintf("capped at $%d", *limit.HardLimitDollars))
		case limit.NoUsageBasedAllowed:
			fact(&b, "Usage-based spend", "not enabled")
		default:
			fact(&b, "Usage-based spend", "enabled, uncapped")
		}
	}
	b.WriteString(`</dl>`)

	usage, err := client.usage(ctx)
	if err != nil {
		fmt.Fprintf(&b, `<p class="err">Could not read usage: %s</p></section>`, html.EscapeString(err.Error()))
		return b.String()
	}
	if len(usage.Models) == 0 {
		b.WriteString(`<p class="since">No usage recorded in this billing period.</p></section>`)
		return b.String()
	}

	// Costliest first: the row someone opens this page to find.
	models := append([]modelSpend(nil), usage.Models...)
	sort.Slice(models, func(i, j int) bool { return models[i].Cents > models[j].Cents })

	b.WriteString(`<table><thead><tr><th>Model</th><th>Tier</th><th>Input</th><th>Output</th>` +
		`<th>Cache read</th><th>Cache write</th><th>Cost</th></tr></thead><tbody>`)
	for _, m := range models {
		fmt.Fprintf(&b, `<tr><td class="mono">%s</td><td>%d</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td></tr>`,
			html.EscapeString(m.Model), m.Tier,
			thousands(m.InputTokens), thousands(m.OutputTokens),
			thousands(m.CacheReadTokens), thousands(m.CacheWriteTokens), dollars(m.Cents))
	}
	fmt.Fprintf(&b, `<tr class="total"><td>Total</td><td></td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td></tr>`,
		thousands(usage.InputTokens), thousands(usage.OutputTokens),
		thousands(usage.CacheReadTokens), thousands(usage.CacheWriteTokens), dollars(usage.Cents))
	b.WriteString(`</tbody></table></section>`)
	return b.String()
}

// parenthesised renders an optional suffix in brackets, and nothing at all
// when there is no value to put in them.
func parenthesised(value string) string {
	if value == "" {
		return ""
	}
	return " (" + value + ")"
}

// dollars renders a cent count as money. The backend reports fractional cents,
// which are real: they add up across a billing period.
func dollars(cents float64) string {
	return fmt.Sprintf("$%.2f", cents/100)
}

// thousands groups a token count so a seven-digit number stays readable.
func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	if n < 0 {
		return s
	}
	var out []byte
	for i, digit := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, digit)
	}
	return string(out)
}

func renderGatewayUsage() string {
	observed := gatewayUsage()
	if len(observed) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<section class="card"><h2>Sent through this gateway</h2>` +
		`<p class="since">Counted since this plugin was last loaded, so it resets on restart. ` +
		`Cursor's own figures above are the billing truth; these only say what passed through here.</p>` +
		`<table><thead><tr><th>Model</th><th>Requests</th><th>Failed</th><th>Input</th><th>Output</th>` +
		`<th>Last used</th></tr></thead><tbody>`)
	for _, row := range observed {
		fmt.Fprintf(&b, `<tr><td class="mono">%s</td><td>%d</td><td>%d</td><td>%s</td><td>%s</td><td>%s</td></tr>`,
			html.EscapeString(row.Model), row.Usage.Requests, row.Usage.Failures,
			thousands(row.Usage.InputTokens), thousands(row.Usage.OutputTokens),
			html.EscapeString(row.Usage.LastUsed.Format("2006-01-02 15:04 MST")))
	}
	b.WriteString(`</tbody></table></section>`)
	return b.String()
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
.total td{font-weight:600;border-top:2px solid var(--line)}
.empty p{color:var(--muted);margin:0}
code{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.88em}
</style>
<main>
<h1>Cursor Quota</h1>
`

const quotaPageFooter = `</main>
`
