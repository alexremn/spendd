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
		{"zero bill and no telemetry", "0", "", 0, "billed=0 attributed=0 unattributed=0 coverage=nil unpriced=0 matched", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A non-token line puts the provider and day in scope even without a billed model.
			exp := &Export{Format: FormatCSV, Days: []string{day}, Lines: []Line{bill(day, "anthropic", "", "other", "0")}}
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
	exp := &Export{
		Format: FormatAnthropic,
		Days:   []string{"2026-11-10", "2026-11-11"},
		Lines: []Line{
			bill("2026-11-10", "anthropic", "Claude-Sonnet-5-5", KindTokens, "0.3"),
			bill("2026-11-10", "anthropic", "claude-sonnet-5-5", KindTokens, "0.173"),
			bill("2026-11-10", "anthropic", "claude-haiku-5-5", KindTokens, "0.15"),
			bill("2026-11-11", "anthropic", "", "code_execution", "0.01"),
			bill("2026-11-10", "anthropic", "", "web_search", "0.03"),
			bill("2026-11-10", "anthropic", "", "web_search", "0.02"),
		},
	}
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
	for name, got := range map[string]string{
		"billed":       pricing.Decimal(rep.Billed),
		"attributed":   pricing.Decimal(rep.Attributed),
		"unattributed": pricing.Decimal(rep.Unattributed),
		"other total":  pricing.Decimal(rep.OtherTotal),
		"out of scope": pricing.Decimal(rep.OutOfScope),
		"unpriced":     fmt.Sprint(rep.UnpricedTokens),
		"providers":    strings.Join(rep.Providers, ","),
		"days":         strings.Join(rep.Days, ","),
		"format":       rep.Format,
		"prices":       rep.PriceTableVersion,
	} {
		want := map[string]string{
			"billed": "0.623", "attributed": "0.473", "unattributed": "0.15", "other total": "0.06",
			"out of scope": "0.794", "unpriced": "1000", "providers": "anthropic",
			"days": "2026-11-10,2026-11-11", "format": FormatAnthropic, "prices": "2026-11-14",
		}[name]
		if got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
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

func TestRunTotalsAreSumsOfRows(t *testing.T) {
	res, exp := joinFixture()

	rep := Run(res, exp)

	billed, attributed, unattributed, other := new(big.Rat), new(big.Rat), new(big.Rat), new(big.Rat)
	for _, r := range rep.Rows {
		billed.Add(billed, r.Billed)
		attributed.Add(attributed, r.Attributed)
		unattributed.Add(unattributed, r.Unattributed)
	}
	for _, o := range rep.Other {
		other.Add(other, o.Cost)
	}
	if billed.Cmp(rep.Billed) != 0 || attributed.Cmp(rep.Attributed) != 0 || unattributed.Cmp(rep.Unattributed) != 0 || other.Cmp(rep.OtherTotal) != 0 {
		t.Errorf("totals %s/%s/%s/%s, rows sum to %s/%s/%s/%s", rep.Billed, rep.Attributed, rep.Unattributed, rep.OtherTotal, billed, attributed, unattributed, other)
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
	rep.Days[0] = "changed"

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
	exp := &Export{Format: FormatAnthropic, Days: []string{day}, Lines: []Line{bill(day, "anthropic", "m", KindTokens, "1")}}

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
