package reconcile

import (
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/alexremn/spendd/internal/analyze"
	"github.com/alexremn/spendd/internal/pricing"
)

func rat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		panic("bad rat " + s)
	}
	return r
}

// trow is a telemetry row; an empty cost means unpriced.
func trow(day, provider, model, cost string, tokens int64) analyze.Row {
	r := analyze.Row{Day: day, Team: "t", Service: "s", Provider: provider, Model: model, TokenType: pricing.Output, Tokens: tokens}
	if cost != "" {
		r.Cost = rat(cost)
	}
	return r
}

// coverAll makes a hand-built export cover every provider on every day, as a cost report does.
func coverAll(e *Export) *Export {
	for _, d := range e.Days {
		for _, p := range e.Providers {
			e.Covered = append(e.Covered, ProviderDay{p, d})
		}
	}
	return e
}

func bill(day, provider, model, kind, cost string) Line {
	return Line{Day: day, Provider: provider, Model: model, Kind: kind, Cost: rat(cost)}
}

func rowString(r Row) string {
	coverage := "nil"
	if r.Coverage != nil {
		coverage = r.Coverage.FloatString(4)
	}
	return fmt.Sprintf("%s %s %s billed=%s attributed=%s unattributed=%s coverage=%s unpriced=%d %s",
		r.Day, r.Provider, r.Model, pricing.Decimal(r.Billed), pricing.Decimal(r.Attributed),
		pricing.Decimal(r.Unattributed), coverage, r.UnpricedTokens, r.Status)
}

func rowStrings(rows []Row) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, rowString(r))
	}
	return out
}

func TestRunStatus(t *testing.T) {
	const day = "2026-11-10"
	tests := []struct {
		name        string
		billed      string // "" = no billed line for the model
		attributed  string // "" = no priced telemetry
		unpriced    int64  // unpriced telemetry tokens for the model
		want        string
		wantWarning string
	}{
		{"billed equals attributed", "1", "1", 0, "billed=1 attributed=1 unattributed=0 coverage=1.0000 unpriced=0 matched", ""},
		{"exactly 1% under is matched", "1", "0.99", 0, "billed=1 attributed=0.99 unattributed=0.01 coverage=0.9900 unpriced=0 matched", ""},
		{"just over 1% under is under_attributed", "1", "0.98999", 0, "billed=1 attributed=0.98999 unattributed=0.01001 coverage=0.9900 unpriced=0 under_attributed", ""},
		{"exactly 1% over is matched", "1", "1.01", 0, "billed=1 attributed=1.01 unattributed=-0.01 coverage=1.0100 unpriced=0 matched", ""},
		{"just over 1% over is over_attributed", "1", "1.01001", 0, "billed=1 attributed=1.01001 unattributed=-0.01001 coverage=1.0100 unpriced=0 over_attributed", "over_attributed for 1 of 1 rows"},
		{"billed without telemetry", "0.15", "", 0, "billed=0.15 attributed=0 unattributed=0.15 coverage=0.0000 unpriced=0 no_telemetry", ""},
		{"billed with only unpriced telemetry", "0.15", "", 500, "billed=0.15 attributed=0 unattributed=0.15 coverage=0.0000 unpriced=500 unpriced", "500 in-scope telemetry tokens have no price"},
		{"telemetry without a bill", "", "0.1", 0, "billed=0 attributed=0.1 unattributed=-0.1 coverage=nil unpriced=0 not_billed", "not_billed for 1 of 1 rows"},
		{"only unpriced telemetry", "", "", 500, "billed=0 attributed=0 unattributed=0 coverage=nil unpriced=500 not_billed", "not_billed for 1 of 1 rows"},
		{"credit without telemetry", "-50", "", 0, "billed=-50 attributed=0 unattributed=-50 coverage=nil unpriced=0 credit", ""},
		{"credit with telemetry", "-1", "0.5", 0, "billed=-1 attributed=0.5 unattributed=-1.5 coverage=nil unpriced=0 credit", "$0.5 of priced telemetry cost is on credit rows"},
		{"priced and unpriced telemetry within 1% is not matched", "1", "1", 500, "billed=1 attributed=1 unattributed=0 coverage=1.0000 unpriced=500 partially_unpriced", "500 in-scope telemetry tokens have no price"},
		{"priced and unpriced telemetry under the bill", "1", "0.5", 500, "billed=1 attributed=0.5 unattributed=0.5 coverage=0.5000 unpriced=500 under_attributed", "500 in-scope telemetry tokens have no price"},
		{"telemetry priced at zero without a bill", "", "0", 0, "billed=0 attributed=0 unattributed=0 coverage=nil unpriced=0 not_billed", "not_billed for 1 of 1 rows"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp := coverAll(&Export{Format: FormatCSV, Days: []string{day}, Providers: []string{"anthropic"}})
			if tt.billed != "" {
				exp.Lines = append(exp.Lines, bill(day, "anthropic", "m", KindTokens, tt.billed))
			}
			res := &analyze.Result{}
			if tt.attributed != "" {
				res.Rows = append(res.Rows, trow(day, "anthropic", "m", tt.attributed, 10))
			}
			if tt.unpriced > 0 {
				res.Rows = append(res.Rows, trow(day, "anthropic", "m", "", tt.unpriced))
			}

			rep := Run(res, exp)

			if len(rep.Rows) != 1 {
				t.Fatalf("rows = %q, want one", rowStrings(rep.Rows))
			}
			if got, want := rowString(rep.Rows[0]), day+" anthropic m "+tt.want; got != want {
				t.Errorf("row:\n got %s\nwant %s", got, want)
			}
			warnings := strings.Join(rep.Warnings, "\n")
			if tt.wantWarning == "" && len(rep.Warnings) > 0 {
				t.Errorf("unexpected warnings %q", rep.Warnings)
			}
			if !strings.Contains(warnings, tt.wantWarning) {
				t.Errorf("warnings %q do not contain %q", rep.Warnings, tt.wantWarning)
			}
		})
	}
}

// joinFixture covers the union of keys, a case-insensitive model join, scope by provider and
// day, unpriced tokens and Other aggregation.
func joinFixture() (*analyze.Result, *Export) {
	exp := coverAll(&Export{
		Format:    FormatAnthropic,
		Days:      []string{"2026-11-10", "2026-11-11"},
		Providers: []string{"anthropic"},
		Lines: []Line{
			bill("2026-11-10", "anthropic", "Claude-Sonnet-5-5", KindTokens, "0.3"),
			bill("2026-11-10", "anthropic", "claude-sonnet-5-5", KindTokens, "0.173"),
			bill("2026-11-10", "anthropic", "claude-haiku-5-5", KindTokens, "0.15"),
			bill("2026-11-11", "anthropic", "", "code_execution", "0.01"),
			bill("2026-11-10", "anthropic", "", "web_search", "0.03"),
			bill("2026-11-10", "anthropic", "", "web_search", "0.02"),
		},
	})
	res := &analyze.Result{
		PriceTableVersion: "2026-11-14",
		Rows: []analyze.Row{
			trow("2026-11-10", "anthropic", "claude-sonnet-5-5", "0.2", 100),
			trow("2026-11-10", "anthropic", "CLAUDE-SONNET-5-5", "0.173", 100),
			trow("2026-11-10", "anthropic", "claude-opus-5-5", "0.1", 100),
			trow("2026-11-10", "anthropic", "claude-haiku-5-5", "", 1000),
			trow("2026-11-12", "anthropic", "claude-sonnet-5-5", "0.5", 100), // day not covered
			trow("2026-11-10", "openai", "gpt-6.1-sol", "0.294", 100),        // provider not covered
			trow("2026-11-10", "groq", "llama", "", 7000),                    // not covered and unpriced
		},
	}
	return res, exp
}

func TestRunJoinsAndScopes(t *testing.T) {
	res, exp := joinFixture()

	rep := Run(res, exp)

	wantRows := []string{
		"2026-11-10 anthropic claude-haiku-5-5 billed=0.15 attributed=0 unattributed=0.15 coverage=0.0000 unpriced=1000 unpriced",
		"2026-11-10 anthropic claude-opus-5-5 billed=0 attributed=0.1 unattributed=-0.1 coverage=nil unpriced=0 not_billed",
		"2026-11-10 anthropic claude-sonnet-5-5 billed=0.473 attributed=0.373 unattributed=0.1 coverage=0.7886 unpriced=0 under_attributed",
	}
	if got := rowStrings(rep.Rows); !slices.Equal(got, wantRows) {
		t.Errorf("rows:\n got %q\nwant %q", got, wantRows)
	}
	var other []string
	for _, o := range rep.Other {
		other = append(other, fmt.Sprintf("%s %s %s %s", o.Day, o.Provider, o.Kind, pricing.Decimal(o.Cost)))
	}
	if want := []string{"2026-11-10 anthropic web_search 0.05", "2026-11-11 anthropic code_execution 0.01"}; !slices.Equal(other, want) {
		t.Errorf("other = %q, want %q", other, want)
	}
	assertTotals(t, rep, map[string]string{
		"billed": "0.623", "attributed": "0.473", "unattributed": "0.25", "over attributed": "0.1",
		"coverage": "0.5987", "credits": "0", "other total": "0.06", "out of scope": "0.794", "unpriced": "1000",
		"providers": "anthropic", "days": "2026-11-10,2026-11-11", "format": FormatAnthropic, "prices": "2026-11-14",
	})
	wantWarnings := []string{"$0.794 of priced telemetry cost", "1000 in-scope telemetry tokens", "not_billed for 1 of 3 rows"}
	if len(rep.Warnings) != len(wantWarnings) || !slices.IsSorted(rep.Warnings) {
		t.Fatalf("warnings = %q, want %d sorted", rep.Warnings, len(wantWarnings))
	}
	for _, w := range wantWarnings {
		if !strings.Contains(strings.Join(rep.Warnings, "\n"), w) {
			t.Errorf("warnings %q do not contain %q", rep.Warnings, w)
		}
	}
}

// assertTotals compares the report's totals, rendered as strings, with want.
func assertTotals(t *testing.T, rep *Report, want map[string]string) {
	t.Helper()
	coverage := "nil"
	if rep.Coverage != nil {
		coverage = rep.Coverage.FloatString(4)
	}
	got := map[string]string{
		"billed":            pricing.Decimal(rep.Billed),
		"attributed":        pricing.Decimal(rep.Attributed),
		"unattributed":      pricing.Decimal(rep.Unattributed),
		"over attributed":   pricing.Decimal(rep.OverAttributed),
		"coverage":          coverage,
		"credits":           pricing.Decimal(rep.Credits),
		"credit attributed": pricing.Decimal(rep.CreditAttributed),
		"other total":       pricing.Decimal(rep.OtherTotal),
		"out of scope":      pricing.Decimal(rep.OutOfScope),
		"unpriced":          fmt.Sprint(rep.UnpricedTokens),
		"providers":         strings.Join(rep.Providers, ","),
		"days":              strings.Join(rep.Days, ","),
		"format":            rep.Format,
		"prices":            rep.PriceTableVersion,
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s = %s, want %s", name, got[name], w)
		}
	}
}

// A model telemetry over-claims does not explain another model's bill.
func TestRunDoesNotNetOverAgainstUnderAttribution(t *testing.T) {
	const day = "2026-11-10"
	exp := coverAll(&Export{Format: FormatCSV, Days: []string{day}, Providers: []string{"anthropic"}, Lines: []Line{
		bill(day, "anthropic", "n1", KindTokens, "100"),
		bill(day, "anthropic", "n2", KindTokens, "100"),
		bill(day, "anthropic", "credit-model", KindTokens, "-50"),
	}})
	res := &analyze.Result{Rows: []analyze.Row{trow(day, "anthropic", "n1", "50", 1), trow(day, "anthropic", "n2", "150", 1)}}

	rep := Run(res, exp)

	wantRows := []string{
		day + " anthropic credit-model billed=-50 attributed=0 unattributed=-50 coverage=nil unpriced=0 credit",
		day + " anthropic n1 billed=100 attributed=50 unattributed=50 coverage=0.5000 unpriced=0 under_attributed",
		day + " anthropic n2 billed=100 attributed=150 unattributed=-50 coverage=1.5000 unpriced=0 over_attributed",
	}
	if got := rowStrings(rep.Rows); !slices.Equal(got, wantRows) {
		t.Errorf("rows:\n got %q\nwant %q", got, wantRows)
	}
	assertTotals(t, rep, map[string]string{
		"billed": "200", "attributed": "200", "unattributed": "50", "over attributed": "50",
		"coverage": "0.7500", "credits": "-50",
	})
	if want := []string{"over_attributed for 1 of 3 rows"}; len(rep.Warnings) != 1 || !strings.HasPrefix(rep.Warnings[0], want[0]) {
		t.Errorf("warnings = %q, want only %q: the credit must not count as over-attributed", rep.Warnings, want)
	}
}

func TestRunTotalsAreSumsOfRows(t *testing.T) {
	res, exp := joinFixture()
	exp.Lines = append(exp.Lines, bill("2026-11-10", "anthropic", "credit-model", KindTokens, "-0.5"))

	rep := Run(res, exp)

	billed, attributed, under, over, credits := new(big.Rat), new(big.Rat), new(big.Rat), new(big.Rat), new(big.Rat)
	for _, r := range rep.Rows {
		if r.Status == Credit {
			credits.Add(credits, r.Billed)
			continue
		}
		billed.Add(billed, r.Billed)
		attributed.Add(attributed, r.Attributed)
		if r.Unattributed.Sign() > 0 {
			under.Add(under, r.Unattributed)
		} else {
			over.Sub(over, r.Unattributed)
		}
	}
	for name, pair := range map[string][2]*big.Rat{
		"billed": {billed, rep.Billed}, "attributed": {attributed, rep.Attributed},
		"unattributed": {under, rep.Unattributed}, "over attributed": {over, rep.OverAttributed}, "credits": {credits, rep.Credits},
	} {
		if pair[0].Cmp(pair[1]) != 0 {
			t.Errorf("%s = %s, rows sum to %s", name, pair[1], pair[0])
		}
	}
	// Nothing is lost by not netting: billed − attributed = unattributed − over-attributed.
	if l, r := new(big.Rat).Sub(rep.Billed, rep.Attributed), new(big.Rat).Sub(rep.Unattributed, rep.OverAttributed); l.Cmp(r) != 0 {
		t.Errorf("billed − attributed = %s, unattributed − over-attributed = %s", l, r)
	}
	explained := new(big.Rat).Sub(rep.Billed, rep.Unattributed)
	if want := explained.Quo(explained, rep.Billed); rep.Coverage.Cmp(want) != 0 || rep.Coverage.Cmp(big.NewRat(1, 1)) > 0 {
		t.Errorf("coverage = %s, want %s and at most 1", rep.Coverage, want)
	}
}

// A cost report whose days have no cost (wrong organisation, billing lag) still covers
// Anthropic on those days: its telemetry is not billed, not out of scope.
func TestRunEmptyExportStillCoversItsProviderAndDays(t *testing.T) {
	exp, err := Parse([]byte(page(bucket("2026-11-10"), bucket("2026-11-11"))), FormatAuto)
	if err != nil {
		t.Fatal(err)
	}
	res := &analyze.Result{Rows: []analyze.Row{
		trow("2026-11-10", "anthropic", "claude-sonnet-5-5", "0.373", 100),
		trow("2026-11-11", "anthropic", "claude-haiku-5-5", "0.05", 100),
		trow("2026-11-10", "openai", "gpt-6.1-sol", "0.1", 100),
	}}

	rep := Run(res, exp)

	want := []string{
		"2026-11-10 anthropic claude-sonnet-5-5 billed=0 attributed=0.373 unattributed=-0.373 coverage=nil unpriced=0 not_billed",
		"2026-11-11 anthropic claude-haiku-5-5 billed=0 attributed=0.05 unattributed=-0.05 coverage=nil unpriced=0 not_billed",
	}
	if got := rowStrings(rep.Rows); !slices.Equal(got, want) {
		t.Errorf("rows:\n got %q\nwant %q", got, want)
	}
	assertTotals(t, rep, map[string]string{"providers": "anthropic", "out of scope": "0.1", "billed": "0", "coverage": "nil", "over attributed": "0.423"})
}

// A CSV covers only the days it has rows for; a zero-cost row without a model makes it cover
// a day the way the cost report's empty bucket does.
func TestRunCSVZeroRowCoversADayLikeTheCostReport(t *testing.T) {
	res := &analyze.Result{Rows: []analyze.Row{
		trow("2026-11-10", "anthropic", "m", "1", 100),
		trow("2026-11-11", "anthropic", "m", "0.5", 100),
	}}
	parse := func(input string) *Export {
		exp, err := Parse([]byte(input), FormatAuto)
		if err != nil {
			t.Fatal(err)
		}
		return exp
	}
	const header = "date,provider,model,cost_usd\n2026-11-10,anthropic,m,1\n"
	want := []string{
		"2026-11-10 anthropic m billed=1 attributed=1 unattributed=0 coverage=1.0000 unpriced=0 matched",
		"2026-11-11 anthropic m billed=0 attributed=0.5 unattributed=-0.5 coverage=nil unpriced=0 not_billed",
	}
	for name, input := range map[string]string{
		"cost report":       page(bucket("2026-11-10", tok("m", "100")), bucket("2026-11-11")),
		"csv with zero row": header + "2026-11-11,anthropic,,0\n",
	} {
		rep := Run(res, parse(input))
		if got := rowStrings(rep.Rows); !slices.Equal(got, want) {
			t.Errorf("%s rows:\n got %q\nwant %q", name, got, want)
		}
		if len(rep.Other) != 0 || rep.OutOfScope.Sign() != 0 {
			t.Errorf("%s: other = %v, out of scope = %s; want none", name, rep.Other, rep.OutOfScope)
		}
	}

	rep := Run(res, parse(header))
	if got := pricing.Decimal(rep.OutOfScope); got != "0.5" {
		t.Errorf("csv without zero row: out of scope = %s, want 0.5", got)
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "a row with an empty model and cost_usd 0 covers a day without cost") {
		t.Errorf("csv day gap not explained: %q", rep.Warnings)
	}
}

func TestRunIsDeterministic(t *testing.T) {
	res, exp := joinFixture()
	want := Run(res, exp)

	slices.Reverse(res.Rows)
	slices.Reverse(exp.Lines)
	slices.Reverse(exp.Days)
	got := Run(res, exp)

	if a, b := rowStrings(got.Rows), rowStrings(want.Rows); !slices.Equal(a, b) {
		t.Errorf("rows depend on input order:\n%q\n%q", a, b)
	}
	if a, b := fmt.Sprint(got.Other), fmt.Sprint(want.Other); a != b {
		t.Errorf("other depends on input order:\n%s\n%s", a, b)
	}
	if !slices.Equal(got.Warnings, want.Warnings) || !slices.Equal(got.Providers, want.Providers) {
		t.Errorf("warnings or providers depend on input order")
	}
}

func TestRunDoesNotModifyOrAliasInputs(t *testing.T) {
	res, exp := joinFixture()
	before := fmt.Sprintf("%v %v", *res, *exp)

	rep := Run(res, exp)
	for _, r := range rep.Rows {
		r.Billed.SetInt64(999)
		r.Attributed.SetInt64(999)
	}
	for _, o := range rep.Other {
		o.Cost.SetInt64(999)
	}
	rep.OutOfScope.SetInt64(999)
	rep.Coverage.SetInt64(999)
	rep.Days[0] = "changed"
	rep.Providers[0] = "changed"

	if after := fmt.Sprintf("%v %v", *res, *exp); after != before {
		t.Errorf("inputs changed:\nbefore %s\nafter  %s", before, after)
	}
}

func TestDemoFixturesReconcileIdentically(t *testing.T) {
	res := &analyze.Result{Rows: []analyze.Row{trow("2026-11-10", "anthropic", "claude-sonnet-5-5", "0.373", 100)}}
	report := Run(res, parseFile(t, "../../testdata/demo/anthropic_cost_report.json"))
	normalised := Run(res, parseFile(t, "../../testdata/demo/billing.csv"))

	want := []string{
		"2026-11-10 anthropic claude-haiku-5-5 billed=0.15 attributed=0 unattributed=0.15 coverage=0.0000 unpriced=0 no_telemetry",
		"2026-11-10 anthropic claude-opus-5-5 billed=0.15 attributed=0 unattributed=0.15 coverage=0.0000 unpriced=0 no_telemetry",
		"2026-11-10 anthropic claude-sonnet-5-5 billed=0.473 attributed=0.373 unattributed=0.1 coverage=0.7886 unpriced=0 under_attributed",
	}
	for name, rep := range map[string]*Report{"cost report": report, "csv": normalised} {
		if got := rowStrings(rep.Rows); !slices.Equal(got, want) {
			t.Errorf("%s rows:\n got %q\nwant %q", name, got, want)
		}
		if got := pricing.Decimal(rep.OtherTotal); got != "0.03" {
			t.Errorf("%s other total = %s, want 0.03", name, got)
		}
	}
}

func TestRunCarriesOverAnalysisWarningsAndFlagsIncompleteExport(t *testing.T) {
	const day = "2026-11-10"
	res := &analyze.Result{
		Rows:     []analyze.Row{trow(day, "anthropic", "m", "1", 10)},
		Warnings: []string{"3 spans dropped", "3 spans dropped", "service \"a\": spans may be sampled"},
	}
	exp := coverAll(&Export{Format: FormatAnthropic, Days: []string{day}, Providers: []string{"anthropic"}, Lines: []Line{bill(day, "anthropic", "m", KindTokens, "1")}})

	complete := Run(res, exp)
	exp.Incomplete = true
	incomplete := Run(res, exp)

	want := []string{"3 spans dropped", "service \"a\": spans may be sampled"}
	if !slices.Equal(complete.Warnings, want) {
		t.Errorf("warnings = %q, want the analysis warnings once each: %q", complete.Warnings, want)
	}
	if len(incomplete.Warnings) != 3 || !strings.Contains(strings.Join(incomplete.Warnings, "\n"), "has_more=true") {
		t.Errorf("incomplete export not flagged: %q", incomplete.Warnings)
	}
	if len(res.Warnings) != 3 {
		t.Errorf("Run modified the analysis warnings: %q", res.Warnings)
	}
}

// A CSV speaks only for the provider-days it has rows for: anthropic on the 12th and openai on
// the 13th say nothing about anthropic on the 13th or openai on the 12th.
func TestRunScopesByProviderDay(t *testing.T) {
	res := &analyze.Result{Rows: []analyze.Row{
		trow("2026-11-12", "anthropic", "claude-sonnet-5-5", "1", 100),
		trow("2026-11-13", "anthropic", "claude-sonnet-5-5", "0.3", 100),
		trow("2026-11-12", "openai", "gpt-6.1-sol", "0.4", 100),
		trow("2026-11-13", "openai", "gpt-6.1-sol", "2", 100),
	}}
	const twoProviders = "date,provider,model,cost_usd\n2026-11-12,anthropic,claude-sonnet-5-5,1\n2026-11-13,openai,gpt-6.1-sol,2\n"
	tests := []struct {
		name           string
		csv            string
		wantRows       []string
		wantOutOfScope string
	}{
		{
			name: "stray provider-days are out of scope",
			csv:  twoProviders,
			wantRows: []string{
				"2026-11-12 anthropic claude-sonnet-5-5 billed=1 attributed=1 unattributed=0 coverage=1.0000 unpriced=0 matched",
				"2026-11-13 openai gpt-6.1-sol billed=2 attributed=2 unattributed=0 coverage=1.0000 unpriced=0 matched",
			},
			wantOutOfScope: "0.7",
		},
		{
			name: "a zero-cost row covers its provider-day only",
			csv:  twoProviders + "2026-11-13,anthropic,,0\n",
			wantRows: []string{
				"2026-11-12 anthropic claude-sonnet-5-5 billed=1 attributed=1 unattributed=0 coverage=1.0000 unpriced=0 matched",
				"2026-11-13 anthropic claude-sonnet-5-5 billed=0 attributed=0.3 unattributed=-0.3 coverage=nil unpriced=0 not_billed",
				"2026-11-13 openai gpt-6.1-sol billed=2 attributed=2 unattributed=0 coverage=1.0000 unpriced=0 matched",
			},
			wantOutOfScope: "0.4",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, err := Parse([]byte(tt.csv), FormatCSV)
			if err != nil {
				t.Fatal(err)
			}

			rep := Run(res, exp)

			if got := rowStrings(rep.Rows); !slices.Equal(got, tt.wantRows) {
				t.Errorf("rows:\n got %q\nwant %q", got, tt.wantRows)
			}
			assertTotals(t, rep, map[string]string{
				"out of scope": tt.wantOutOfScope, "providers": "anthropic,openai", "days": "2026-11-12,2026-11-13",
			})
			if !strings.Contains(strings.Join(rep.Warnings, "\n"), "CSV bill has no rows for that provider") {
				t.Errorf("provider-day gap not explained: %q", rep.Warnings)
			}
		})
	}
}

// A zero-cost CSV row with a model only marks its day as covered: with no telemetry for the
// model there is nothing to compare, and nothing is matched.
func TestRunZeroBillWithoutTelemetryHasNoRow(t *testing.T) {
	exp, err := Parse([]byte("date,provider,model,cost_usd\n2026-11-10,anthropic,m,0\n2026-11-10,anthropic,n,1\n"), FormatCSV)
	if err != nil {
		t.Fatal(err)
	}

	rep := Run(&analyze.Result{Rows: []analyze.Row{trow("2026-11-10", "anthropic", "n", "1", 10)}}, exp)

	want := []string{"2026-11-10 anthropic n billed=1 attributed=1 unattributed=0 coverage=1.0000 unpriced=0 matched"}
	if got := rowStrings(rep.Rows); !slices.Equal(got, want) {
		t.Errorf("rows:\n got %q\nwant %q", got, want)
	}
}

// A charge and a credit that net to zero were still billed: the row stays, so they are not
// lost, and telemetry on it is over the bill rather than "not billed".
func TestRunKeepsBillLinesThatNetToZero(t *testing.T) {
	const day = "2026-11-10"
	exp := coverAll(&Export{Format: FormatCSV, Days: []string{day}, Providers: []string{"anthropic"}, Lines: []Line{
		bill(day, "anthropic", "m", KindTokens, "5"), bill(day, "anthropic", "m", KindTokens, "-5"),
		bill(day, "anthropic", "n", KindTokens, "5"), bill(day, "anthropic", "n", KindTokens, "-5"),
	}})
	res := &analyze.Result{Rows: []analyze.Row{trow(day, "anthropic", "n", "3", 10)}}

	rep := Run(res, exp)

	want := []string{
		day + " anthropic m billed=0 attributed=0 unattributed=0 coverage=nil unpriced=0 matched",
		day + " anthropic n billed=0 attributed=3 unattributed=-3 coverage=nil unpriced=0 over_attributed",
	}
	if got := rowStrings(rep.Rows); !slices.Equal(got, want) {
		t.Errorf("rows:\n got %q\nwant %q", got, want)
	}
}

// Telemetry on a credit row stays out of the attributed total, as the credit stays out of
// billed, but it is totalled and named so that it is not lost.
func TestRunSurfacesTelemetryOnCreditRows(t *testing.T) {
	const day = "2026-11-10"
	exp := coverAll(&Export{Format: FormatCSV, Days: []string{day}, Providers: []string{"anthropic"}, Lines: []Line{
		bill(day, "anthropic", "m", KindTokens, "-5"),
		bill(day, "anthropic", "n", KindTokens, "10"),
	}})
	res := &analyze.Result{Rows: []analyze.Row{trow(day, "anthropic", "m", "3", 10)}}

	rep := Run(res, exp)

	assertTotals(t, rep, map[string]string{
		"billed": "10", "attributed": "0", "unattributed": "10", "coverage": "0.0000",
		"credits": "-5", "credit attributed": "3",
	})
	want := "$3 of priced telemetry cost is on credit rows"
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), want) {
		t.Errorf("warnings %q do not contain %q", rep.Warnings, want)
	}
}

func TestRunCarriesOverExportWarnings(t *testing.T) {
	exp, err := Parse([]byte("date,provider,model,cost_usd\n2026-11-10,anthropic,m,1\n2026-11-10,anthropic,m,1\n"), FormatCSV)
	if err != nil {
		t.Fatal(err)
	}

	rep := Run(&analyze.Result{}, exp)

	assertTotals(t, rep, map[string]string{"billed": "2"})
	if !slices.Equal(rep.Warnings, exp.Warnings) || len(rep.Warnings) != 1 {
		t.Errorf("warnings = %q, want the export's %q", rep.Warnings, exp.Warnings)
	}
}
