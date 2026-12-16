package output

import (
	"bytes"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/alexremn/spendd/internal/analyze"
	"github.com/alexremn/spendd/internal/attribution"
	"github.com/alexremn/spendd/internal/pricing"
)

func renderTable(t *testing.T, r *analyze.Result, dims ...Dimension) string {
	t.Helper()
	var buf bytes.Buffer
	if err := Table(&buf, r, dims); err != nil {
		t.Fatalf("Table: %v", err)
	}
	return buf.String()
}

// line returns the only output line starting with prefix and containing all of parts.
func line(t *testing.T, out, prefix string, parts ...string) string {
	t.Helper()
	var found []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) && containsAll(l, parts) {
			found = append(found, l)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one line starting with %q containing %q, got %d in:\n%s", prefix, parts, len(found), out)
	}
	return found[0]
}

func containsAll(s string, parts []string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

func row(team, service, model string, typ pricing.TokenType, tokens int64, cost *big.Rat) analyze.Row {
	return analyze.Row{Day: "2026-11-10", Team: team, Unassigned: team == attribution.Unassigned, Service: service, Provider: "p", Model: model, TokenType: typ, Tokens: tokens, Cost: cost}
}

func TestTableGroupsSumAndMark(t *testing.T) {
	r := &analyze.Result{Rows: []analyze.Row{
		row("payments", "checkout", "m1", pricing.Input, 1_234_567, big.NewRat(2469, 2)),
		row("payments", "checkout", "m1", pricing.Output, 1_000, nil),
		row("payments", "checkout", "m4", pricing.Input, 1_000, big.NewRat(1, 1000)),
		row("payments", "checkout", "m4", pricing.Output, 2_000, big.NewRat(2, 100)),
		row(attribution.Unassigned, "", "m2", pricing.Input, 500, nil),
		row(attribution.Unassigned, "", "m3", pricing.Input, 100, big.NewRat(1, 2)),
	}}
	out := renderTable(t, r, DimTeam, DimService, DimModel)

	tests := []struct {
		name, prefix, model, wantTokens, wantCost string
	}{
		{"fully unpriced group", "(unassigned)", " m2 ", "500", "unpriced"},
		{"priced group", "(unassigned)", " m3 ", "100", "0.5000"},
		{"partially unpriced group, thousands separators", "payments", " m1 ", "1,235,567", "1,234.5000 *"},
		{"sum of two priced rows", "payments", " m4 ", "3,000", "0.0210"},
		{"total", "TOTAL", "", "1,239,167", "1,235.0210 *"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := line(t, out, tt.prefix, tt.model, " "+tt.wantTokens+" ")
			if !strings.HasSuffix(l, " "+tt.wantCost) {
				t.Errorf("cost: got line %q, want it to end in %q", l, tt.wantCost)
			}
		})
	}
	if f := strings.Fields(line(t, out, "(unassigned)", " m3 ")); f[1] != "-" {
		t.Errorf("empty service cell = %q, want -", f[1])
	}
	if got, want := strings.Fields(strings.Split(out, "\n")[0]), []string{"TEAM", "SERVICE", "MODEL", "TOKENS", "COST", "(USD)"}; !slices.Equal(got, want) {
		t.Errorf("header = %q, want %q", got, want)
	}
	if !strings.Contains(out, "\n* excludes unpriced tokens\n") {
		t.Errorf("footnote for * missing:\n%s", out)
	}
}

func TestTableTotal(t *testing.T) {
	priced := row("a", "s", "m", pricing.Input, 10, big.NewRat(1, 4))
	unpriced := row("a", "s", "x", pricing.Input, 5, nil)
	tests := []struct {
		name         string
		rows         []analyze.Row
		wantTotal    string
		wantFootnote bool
	}{
		{"all priced", []analyze.Row{priced}, "0.2500", false},
		{"partly unpriced", []analyze.Row{priced, unpriced}, "0.2500 *", true},
		// No group is partial here, but the total still leaves the unpriced team out.
		{"priced and unpriced groups", []analyze.Row{priced, row("b", "s", "x", pricing.Input, 5, nil)}, "0.2500 *", true},
		// Zero would read as "free"; the tokens have no known price.
		{"all unpriced", []analyze.Row{unpriced}, "unpriced", false},
		{"nothing counted", nil, "0.0000", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := renderTable(t, &analyze.Result{Rows: tt.rows}, DimTeam)
			if l := line(t, out, "TOTAL"); !strings.HasSuffix(l, " "+tt.wantTotal) {
				t.Errorf("TOTAL line %q, want cost %q", l, tt.wantTotal)
			}
			if got := strings.Contains(out, "* excludes unpriced tokens"); got != tt.wantFootnote {
				t.Errorf("footnote present = %v, want %v", got, tt.wantFootnote)
			}
		})
	}
}

func TestTableSummaryLines(t *testing.T) {
	unassigned := &analyze.Result{Rows: []analyze.Row{row(attribution.Unassigned, "s", "m", pricing.Input, 10, big.NewRat(1, 2))}}
	tests := []struct {
		name          string
		r             *analyze.Result
		want, notWant []string
	}{
		{
			name:    "empty result",
			r:       &analyze.Result{PriceTableVersion: "v1"},
			want:    []string{"Counted:    no token usage found\n", "Semconv:    https://", "Prices:     table v1, USD list prices\n"},
			notWant: []string{"Window:", "Unpriced:", "Unassigned:", "Cost check:", "Warnings:"},
		},
		{
			name: "window, unpriced, counting and warnings",
			r:    sampleResult(),
			want: []string{
				"Window:     2026-11-10T10:00:03Z .. 2026-11-11T10:00:00Z (UTC)\n",
				"Unpriced:   60,000 tokens have no price and are NOT in the total\n",
				"Counted:    2 spans counted · 1 re-delivered spans dropped\n",
				"\nWarnings:\n  ! UNPRICED groq/llama: 60000 tokens have no cost\n",
			},
			// The unassigned row is unpriced, so no unassigned cost is reported.
			notWant: []string{"Unassigned:"},
		},
		{
			name:    "unassigned cost",
			r:       unassigned,
			want:    []string{"Unassigned: $0.5000 (100.0%) matched no team\n"},
			notWant: []string{"Window:", "Unpriced:", "Warnings:"},
		},
		{
			name: "cost check that matches",
			r:    &analyze.Result{CostCheck: analyze.CostCheck{Calls: 2, Reported: big.NewRat(1, 2), Priced: big.NewRat(1, 2)}},
			want: []string{"Cost check: 2 calls match the cost their spans reported ($0.5000)\n"},
		},
		{
			name: "cost check that differs",
			r: &analyze.Result{CostCheck: analyze.CostCheck{
				Calls: 4, Differ: 1, Unpriced: 1, Reported: big.NewRat(8401, 1000), Priced: big.NewRat(37, 5),
			}},
			want: []string{"Cost check: 1 of 4 calls differ from the cost their spans reported (reported $8.4010, priced $7.4000) · 1 calls not priced in full\n"},
		},
		{
			name:    "cost check with nothing priced",
			r:       &analyze.Result{CostCheck: analyze.CostCheck{Unpriced: 3, Reported: new(big.Rat), Priced: new(big.Rat)}},
			want:    []string{"Cost check: 3 calls reported a cost, none could be priced in full\n"},
			notWant: []string{"match"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := renderTable(t, tt.r, DefaultGroupBy...)
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
			for _, w := range tt.notWant {
				if strings.Contains(out, w) {
					t.Errorf("unexpected %q in:\n%s", w, out)
				}
			}
		})
	}
}

func TestTableReplacesControlCharacters(t *testing.T) {
	r := &analyze.Result{
		Rows:     []analyze.Row{row("t\x1b[31m", "s\r", "m\x00", pricing.Input, 1, big.NewRat(1, 1))},
		Warnings: []string{"w\x1b]0;title\a"},
	}
	out := renderTable(t, r, DefaultGroupBy...)
	for _, c := range out {
		if c != '\n' && (c < 0x20 || c == 0x7f) {
			t.Fatalf("control character %q in output:\n%q", c, out)
		}
	}
	for _, want := range []string{"t�[31m", "s�", "m�", "! w�]0;title�"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestClean(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"terminal title escape", "\x1b]0;x\x07", "�]0;x�"},
		{"C1 control", "a\u0085b", "a�b"},
		{"bidi embeddings and overrides", "\u202Aa\u202Bb\u202Cc\u202Dd\u202Ee", "�a�b�c�d�e"},
		{"bidi isolates", "\u2066a\u2067b\u2068c\u2069", "�a�b�c�"},
		{"directional marks", "a\u200Eb\u200Fc", "a�b�c"},
		{"zero-width characters", "a\u200Bb\u200Cc\u200Dd\u2060e\uFEFF", "a�b�c�d�e�"},
		{"line and paragraph separators", "a\u2028b\u2029c", "a�b�c"},
		{"ordinary names are untouched", "claude-sonnet-5-5 café 名前 🙂 a=b", "claude-sonnet-5-5 café 名前 🙂 a=b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Clean(tt.in); got != tt.want {
				t.Errorf("Clean(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestTableKeepsGroupsWithSeparatorCharactersApart(t *testing.T) {
	// Joined with a NUL separator, both rows would become the group "a\x00b\x00c".
	r := &analyze.Result{Rows: []analyze.Row{
		row("a\x00b", "c", "m", pricing.Input, 100, big.NewRat(1, 1)),
		row("a", "b\x00c", "m", pricing.Input, 200, big.NewRat(2, 1)),
	}}
	out := renderTable(t, r, DimTeam, DimService)
	line(t, out, "a�b", " c ", " 100 ")
	line(t, out, "a ", " b�c ", " 200 ")
}

func TestNumberFormatting(t *testing.T) {
	ints := map[int64]string{0: "0", 999: "999", 1000: "1,000", 123456: "123,456", 1234567: "1,234,567"}
	for n, want := range ints {
		if got := integer(n); got != want {
			t.Errorf("integer(%d) = %q, want %q", n, got, want)
		}
	}
	amounts := map[string]string{"0": "0.0000", "1234.5": "1,234.5000", "0.00005": "0.0001", "1000000": "1,000,000.0000"}
	for in, want := range amounts {
		r, _ := new(big.Rat).SetString(in)
		if got := money(r); got != want {
			t.Errorf("money(%s) = %q, want %q", in, got, want)
		}
	}
}

func TestParseGroupBy(t *testing.T) {
	tests := []struct {
		in      string
		want    []Dimension
		wantErr bool
	}{
		{in: "team", want: []Dimension{DimTeam}},
		{in: "day, provider,model", want: []Dimension{DimDay, DimProvider, DimModel}},
		{in: "namespace,environment,token_type,service", want: []Dimension{DimNamespace, DimEnvironment, DimTokenType, DimService}},
		{in: "", wantErr: true},
		{in: "team,", wantErr: true},
		{in: "cost", wantErr: true},
		{in: "team,team", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseGroupBy(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOutputsDoNotMutateResult(t *testing.T) {
	r := sampleResult()
	// A second priced row in the first row's group: summing into the first row's Rat would
	// mutate it.
	again := r.Rows[0]
	again.Day, again.Cost = "2026-11-11", big.NewRat(1, 100)
	r.Rows = append(r.Rows, again)
	before := fmt.Sprintf("%+v", *r)
	writers := map[string]func(*bytes.Buffer) error{
		"table": func(b *bytes.Buffer) error { return Table(b, r, DefaultGroupBy) },
		"json":  func(b *bytes.Buffer) error { return JSON(b, r) },
		"focus": func(b *bytes.Buffer) error { return FocusCSV(b, r) },
	}
	for name, write := range writers {
		if err := write(&bytes.Buffer{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if after := fmt.Sprintf("%+v", *r); after != before {
			t.Errorf("%s mutated the result:\nbefore %s\nafter  %s", name, before, after)
		}
	}
}
