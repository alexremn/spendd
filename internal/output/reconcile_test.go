package output

import (
	"bytes"
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/alexremn/spendd/internal/reconcile"
)

func recRat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		panic("bad rat " + s)
	}
	return r
}

func recRow(day, provider, model, billed, attributed string, status reconcile.Status) reconcile.Row {
	r := reconcile.Row{Day: day, Provider: provider, Model: model, Billed: recRat(billed), Attributed: recRat(attributed), Status: status}
	r.Unattributed = new(big.Rat).Sub(r.Billed, r.Attributed)
	if r.Billed.Sign() != 0 {
		r.Coverage = new(big.Rat).Quo(r.Attributed, r.Billed)
	}
	return r
}

// recReport is a hand-built report with the given providers.
func recReport(providers ...string) *reconcile.Report {
	return &reconcile.Report{
		Format:    reconcile.FormatAnthropic,
		Providers: providers,
		Days:      []string{"2026-11-10", "2026-11-11"},
		Rows: []reconcile.Row{
			recRow("2026-11-10", "anthropic", "claude-haiku-5-5", "0.15", "0", reconcile.NoTelemetry),
			recRow("2026-11-10", "anthropic", "claude-sonnet-5-5", "0.473", "0.373", reconcile.UnderAttributed),
			recRow("2026-11-10", providers[len(providers)-1], "gpt-6.1-sol", "0", "0.1", reconcile.NotBilled),
		},
		Billed:       recRat("0.623"),
		Attributed:   recRat("0.473"),
		Unattributed: recRat("0.15"),
		Other: []reconcile.Other{
			{Day: "2026-11-10", Provider: "anthropic", Kind: "web_search", Cost: recRat("0.03")},
			{Day: "2026-11-11", Provider: "anthropic", Kind: "code_execution", Cost: recRat("0.01")},
		},
		OtherTotal:        recRat("0.04"),
		OutOfScope:        recRat("0.294"),
		UnpricedTokens:    12,
		Warnings:          []string{"1 rows not_billed: hint", "$0.294 of priced telemetry cost is out"},
		PriceTableVersion: "2026-11-14",
	}
}

func TestReconcileTableSingleProvider(t *testing.T) {
	var out bytes.Buffer
	if err := ReconcileTable(&out, recReport("anthropic")); err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"DAY         MODEL              BILLED  ATTRIBUTED  UNATTRIBUTED  COVERAGE  STATUS",
		"2026-11-10  claude-haiku-5-5   0.1500      0.0000        0.1500      0.0%  no_telemetry",
		"2026-11-10  claude-sonnet-5-5  0.4730      0.3730        0.1000     78.9%  under_attributed",
		"2026-11-10  gpt-6.1-sol        0.0000      0.1000       -0.1000       n/a  not_billed",
		"TOTAL                          0.6230      0.4730        0.1500     75.9%",
		"",
		"Unattributed: $0.1500 of $0.6230 billed token spend (24.1%) is not explained by telemetry",
		"Billing:      anthropic-cost-report · anthropic · 2026-11-10 .. 2026-11-11 (2 days)",
		"Not token-attributable: $0.0400",
		"  2026-11-10  anthropic  web_search      $0.0300",
		"  2026-11-11  anthropic  code_execution  $0.0100",
		"Prices:       table 2026-11-14, USD list prices",
		"",
		"Warnings:",
		"  ! 1 rows not_billed: hint",
		"  ! $0.294 of priced telemetry cost is out",
		"",
	}, "\n")
	if out.String() != want {
		t.Errorf("table:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestReconcileTableMultiProviderAddsProviderColumn(t *testing.T) {
	var out bytes.Buffer
	if err := ReconcileTable(&out, recReport("anthropic", "openai")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"DAY         PROVIDER   MODEL              BILLED  ATTRIBUTED  UNATTRIBUTED  COVERAGE  STATUS\n",
		"2026-11-10  openai     gpt-6.1-sol        0.0000      0.1000       -0.1000       n/a  not_billed\n",
		"TOTAL                                     0.6230      0.4730        0.1500     75.9%\n",
		"Billing:      anthropic-cost-report · anthropic, openai · ",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("table does not contain %q:\n%s", want, out.String())
		}
	}
}

func TestReconcileTableUnattributedWording(t *testing.T) {
	tests := []struct {
		name, billed, attributed, want string
	}{
		{"under", "1", "0.25", "Unattributed: $0.7500 of $1.0000 billed token spend (75.0%) is not explained by telemetry\n"},
		{"fully explained", "1", "1", "Unattributed: none; telemetry explains all $1.0000 of billed token spend\n"},
		{"over", "1", "1.5", "Unattributed: none; telemetry claims $0.5000 more than the $1.0000 of billed token spend\n"},
		{"nothing billed", "0", "0", "Unattributed: none; the export has no billed token spend\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep := recReport("anthropic")
			rep.Billed, rep.Attributed = recRat(tt.billed), recRat(tt.attributed)
			rep.Unattributed = new(big.Rat).Sub(rep.Billed, rep.Attributed)
			var out bytes.Buffer
			if err := ReconcileTable(&out, rep); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), tt.want) {
				t.Errorf("table does not contain %q:\n%s", tt.want, out.String())
			}
		})
	}
}

func TestReconcileTableReplacesControlCharacters(t *testing.T) {
	rep := recReport("anthropic")
	rep.Rows[0].Model = "evil\x1b[31m"
	rep.Other[0].Kind = "kind\x07"
	rep.Providers = []string{"anthropic\r"}
	rep.Warnings = []string{"warn\x1b]0;x"}
	var out bytes.Buffer
	if err := ReconcileTable(&out, rep); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(out.String(), "\x1b\x07\r") {
		t.Errorf("control characters reached the table:\n%q", out.String())
	}
	if !strings.Contains(out.String(), "evil\uFFFD[31m") {
		t.Errorf("model not rendered with a replacement character:\n%s", out.String())
	}
}

func TestReconcileJSON(t *testing.T) {
	rep := recReport("anthropic")
	var first, second bytes.Buffer
	if err := ReconcileJSON(&first, rep); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileJSON(&second, rep); err != nil {
		t.Fatal(err)
	}
	if first.String() != second.String() {
		t.Error("JSON output is not deterministic")
	}
	if !strings.HasSuffix(first.String(), "}\n") || !strings.Contains(first.String(), "\n  \"kind\": \"reconciliation\",\n") {
		t.Errorf("want 2-space indented JSON with a trailing newline:\n%s", first.String())
	}

	var doc struct {
		SchemaVersion string `json:"schema_version"`
		Kind          string `json:"kind"`
		Billing       struct {
			Format    string   `json:"format"`
			Providers []string `json:"providers"`
			Days      []string `json:"days"`
		} `json:"billing"`
		Pricing  map[string]string `json:"pricing"`
		Totals   map[string]any    `json:"totals"`
		Rows     []map[string]any  `json:"rows"`
		Other    []map[string]any  `json:"other"`
		Warnings []string          `json:"warnings"`
	}
	if err := json.Unmarshal(first.Bytes(), &doc); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, first.String())
	}
	if doc.SchemaVersion != "spendd/v1alpha1" || doc.Kind != "reconciliation" {
		t.Errorf("schema_version/kind = %q/%q", doc.SchemaVersion, doc.Kind)
	}
	if doc.Billing.Format != reconcile.FormatAnthropic || len(doc.Billing.Providers) != 1 || len(doc.Billing.Days) != 2 {
		t.Errorf("billing = %+v", doc.Billing)
	}
	if doc.Pricing["table_version"] != "2026-11-14" || doc.Pricing["currency"] != "USD" {
		t.Errorf("pricing = %v", doc.Pricing)
	}
	wantTotals := map[string]any{
		"billed_usd": "0.623", "attributed_usd": "0.473", "unattributed_usd": "0.15", "coverage": "0.7592",
		"other_usd": "0.04", "out_of_scope_usd": "0.294", "unpriced_tokens": float64(12),
	}
	assertFields(t, "totals", doc.Totals, wantTotals)
	if len(doc.Rows) != 3 {
		t.Fatalf("rows = %v", doc.Rows)
	}
	assertFields(t, "rows[1]", doc.Rows[1], map[string]any{
		"day": "2026-11-10", "provider": "anthropic", "model": "claude-sonnet-5-5", "billed_usd": "0.473",
		"attributed_usd": "0.373", "unattributed_usd": "0.1", "coverage": "0.7886", "status": "under_attributed",
		"unpriced_tokens": float64(0),
	})
	assertFields(t, "rows[2]", doc.Rows[2], map[string]any{"coverage": nil, "unattributed_usd": "-0.1", "status": "not_billed"})
	if len(doc.Other) != 2 {
		t.Fatalf("other = %v", doc.Other)
	}
	assertFields(t, "other[0]", doc.Other[0], map[string]any{"day": "2026-11-10", "provider": "anthropic", "kind": "web_search", "cost_usd": "0.03"})
	if len(doc.Warnings) != 2 {
		t.Errorf("warnings = %q", doc.Warnings)
	}
}

func TestReconcileJSONEmptyArraysAreNotNull(t *testing.T) {
	rep := &reconcile.Report{
		Format: reconcile.FormatCSV, Billed: new(big.Rat), Attributed: new(big.Rat), Unattributed: new(big.Rat),
		OtherTotal: new(big.Rat), OutOfScope: new(big.Rat),
	}
	var out bytes.Buffer
	if err := ReconcileJSON(&out, rep); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ReplaceAll(out.String(), `"coverage": null`, ""), "null") {
		t.Errorf("null outside coverage:\n%s", out.String())
	}
	if !strings.Contains(out.String(), `"coverage": null`) {
		t.Errorf("want null coverage when nothing was billed:\n%s", out.String())
	}
}

func assertFields(t *testing.T, name string, got, want map[string]any) {
	t.Helper()
	for k, v := range want {
		gv, ok := got[k]
		if !ok || gv != v {
			t.Errorf("%s.%s = %v (present %v), want %v", name, k, gv, ok, v)
		}
	}
}
