package output

import (
	"bytes"
	"encoding/csv"
	"math/big"
	"slices"
	"testing"

	"github.com/alexremn/spendd/internal/analyze"
	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

var wantFocusHeader = []string{
	"BillingCurrency", "ChargeCategory", "ChargeDescription", "ChargeFrequency",
	"ChargePeriodStart", "ChargePeriodEnd", "ConsumedQuantity", "ConsumedUnit",
	"ListCost", "ListUnitPrice", "PricingQuantity", "PricingUnit",
	"ServiceCategory", "ServiceSubcategory", "ServiceProviderName", "Tags",
	"x_Team", "x_Unassigned", "x_ServiceName", "x_ServiceNamespace", "x_K8sNamespace", "x_Environment",
	"x_GenAiProviderName", "x_GenAiModel", "x_GenAiTokenType", "x_CostSource",
	"x_PriceRef", "x_PriceTableVersion", "x_Signal", "x_SemconvSchemaUrl",
}

// focusRecords renders r and returns its records as maps keyed by column name. The csv
// reader rejects records whose field count differs from the header's.
func focusRecords(t *testing.T, r *analyze.Result) (raw []byte, records []map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	if err := FocusCSV(&buf, r); err != nil {
		t.Fatalf("FocusCSV: %v", err)
	}
	all, err := csv.NewReader(bytes.NewReader(buf.Bytes())).ReadAll()
	if err != nil {
		t.Fatalf("output is not well-formed CSV: %v\n%s", err, buf.Bytes())
	}
	if !slices.Equal(all[0], wantFocusHeader) {
		t.Fatalf("header\n got %v\nwant %v", all[0], wantFocusHeader)
	}
	for _, rec := range all[1:] {
		m := map[string]string{}
		for i, col := range all[0] {
			m[col] = rec[i]
		}
		records = append(records, m)
	}
	return buf.Bytes(), records
}

func TestFocusCSVRecords(t *testing.T) {
	raw, recs := focusRecords(t, sampleResult())
	if len(recs) != 2 {
		t.Fatalf("got %d records, want 2", len(recs))
	}
	if bytes.Contains(raw, []byte("\r\n")) {
		t.Error("records must end with \\n, not \\r\\n")
	}
	priced := map[string]string{
		"BillingCurrency": "USD", "ChargeCategory": "Usage",
		"ChargeDescription": "claude-sonnet-5-5 input tokens (list-price estimate from telemetry)",
		"ChargeFrequency":   "Usage-Based",
		"ChargePeriodStart": "2026-11-10T00:00:00Z", "ChargePeriodEnd": "2026-11-11T00:00:00Z",
		"ConsumedQuantity": "80000", "ConsumedUnit": "Tokens",
		"ListCost": "0.16", "ListUnitPrice": "2", "PricingQuantity": "0.08", "PricingUnit": "1000000 Tokens",
		"ServiceCategory": "AI and Machine Learning", "ServiceSubcategory": "Generative AI",
		"ServiceProviderName": "anthropic",
		"Tags":                `{"environment":"prod","k8s_namespace":"payments","service":"checkout-api","team":"payments"}`,
		"x_Team":              "payments", "x_Unassigned": "false", "x_ServiceName": "checkout-api", "x_ServiceNamespace": "",
		"x_K8sNamespace": "payments", "x_Environment": "prod",
		"x_GenAiProviderName": "anthropic", "x_GenAiModel": "claude-sonnet-5-5", "x_GenAiTokenType": "input",
		"x_CostSource": "telemetry-estimate", "x_PriceRef": "anthropic/claude-sonnet-5-5",
		"x_PriceTableVersion": "2026-11-14", "x_Signal": "spans", "x_SemconvSchemaUrl": source.SemconvSchemaURL,
	}
	for col, want := range priced {
		if got := recs[0][col]; got != want {
			t.Errorf("priced %s = %q, want %q", col, got, want)
		}
	}
	unpriced := map[string]string{
		"ListCost": "", "ListUnitPrice": "", "x_PriceRef": "", "ConsumedQuantity": "60000", "PricingQuantity": "0.06",
		"Tags": `{"service":"lab","team":"(unassigned)"}`, "x_Unassigned": "true",
	}
	for col, want := range unpriced {
		if got := recs[1][col]; got != want {
			t.Errorf("unpriced %s = %q, want %q", col, got, want)
		}
	}
}

func TestFocusCSVEmptyResultIsHeaderOnly(t *testing.T) {
	if _, recs := focusRecords(t, &analyze.Result{}); len(recs) != 0 {
		t.Errorf("got %d records, want none", len(recs))
	}
}

func TestFocusCSVChargePeriod(t *testing.T) {
	tests := []struct {
		name, day, start, end string
	}{
		{"within a month", "2026-11-10", "2026-11-10T00:00:00Z", "2026-11-11T00:00:00Z"},
		{"across a month boundary", "2026-10-31", "2026-10-31T00:00:00Z", "2026-11-01T00:00:00Z"},
		{"across a year boundary", "2026-12-31", "2026-12-31T00:00:00Z", "2027-01-01T00:00:00Z"},
		{"leap day", "2028-02-28", "2028-02-28T00:00:00Z", "2028-02-29T00:00:00Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, recs := focusRecords(t, &analyze.Result{Rows: []analyze.Row{{Day: tt.day, Tokens: 1}}})
			if got := recs[0]["ChargePeriodStart"]; got != tt.start {
				t.Errorf("ChargePeriodStart = %q, want %q", got, tt.start)
			}
			if got := recs[0]["ChargePeriodEnd"]; got != tt.end {
				t.Errorf("ChargePeriodEnd = %q, want %q", got, tt.end)
			}
		})
	}
}

func TestFocusCSVRejectsMalformedDay(t *testing.T) {
	r := &analyze.Result{Rows: []analyze.Row{{Day: "11/10/2026", Tokens: 1}}}
	if err := FocusCSV(&bytes.Buffer{}, r); err == nil {
		t.Error("want an error for a malformed day")
	}
}

func TestFocusCSVExactDecimals(t *testing.T) {
	tests := []struct {
		name                                 string
		tokens                               int64
		rate                                 *big.Rat // USD per 1M tokens
		listCost, unitPrice, pricingQuantity string
	}{
		{"3 tokens at $0.1/1M", 3, big.NewRat(1, 10), "0.0000003", "0.1", "0.000003"},
		{"1 token at $0.075/1M", 1, big.NewRat(75, 1000), "0.000000075", "0.075", "0.000001"},
		{"1.5M tokens at $2.50/1M", 1_500_000, big.NewRat(5, 2), "3.75", "2.5", "1.5"},
		{"free", 10, new(big.Rat), "0", "0", "0.00001"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := analyze.Row{Day: "2026-11-10", Tokens: tt.tokens, Cost: pricing.Cost(tt.tokens, tt.rate)}
			_, recs := focusRecords(t, &analyze.Result{Rows: []analyze.Row{row}})
			for col, want := range map[string]string{"ListCost": tt.listCost, "ListUnitPrice": tt.unitPrice, "PricingQuantity": tt.pricingQuantity} {
				if got := recs[0][col]; got != want {
					t.Errorf("%s = %q, want %q", col, got, want)
				}
			}
		})
	}
}

func TestFocusCSVNeutralisesUntrustedCells(t *testing.T) {
	row := analyze.Row{
		Day: "2026-11-10", Tokens: 1, Signal: "spans",
		Team:             "=HYPERLINK(\"http://x\")",
		Service:          "+cmd|' /C calc'!A0",
		ServiceNamespace: "-2+3",
		K8sNamespace:     "@SUM(A1)",
		Environment:      "\tprod",
		Provider:         "\rprov",
		Model:            "=evil\x1b[2J\nmodel",
		PriceRef:         "safe",
	}
	_, recs := focusRecords(t, &analyze.Result{Rows: []analyze.Row{row}, PriceTableVersion: "-v1"})
	rec := recs[0]
	want := map[string]string{
		"x_Team":              "'=HYPERLINK(\"http://x\")",
		"x_ServiceName":       "'+cmd|' /C calc'!A0",
		"x_ServiceNamespace":  "'-2+3",
		"x_K8sNamespace":      "'@SUM(A1)",
		"x_Environment":       "'�prod",
		"x_GenAiProviderName": "'�prov",
		"ServiceProviderName": "'�prov",
		"x_GenAiModel":        "'=evil�[2J�model",
		"ChargeDescription":   "'=evil�[2J�model  tokens (list-price estimate from telemetry)",
		"x_PriceTableVersion": "'-v1",
		"x_PriceRef":          "safe",
		// Inside the JSON object a formula prefix is harmless; the cell starts with "{".
		"Tags": "{\"environment\":\"�prod\"," +
			`"k8s_namespace":"@SUM(A1)","service":"+cmd|' /C calc'!A0","team":"=HYPERLINK(\"http://x\")"}`,
	}
	for col, w := range want {
		if got := rec[col]; got != w {
			t.Errorf("%s = %q, want %q", col, got, w)
		}
	}
	for col, v := range rec {
		for _, r := range v {
			if r < 0x20 || r == 0x7f {
				t.Errorf("%s contains control character %q", col, r)
			}
		}
	}
}

func TestCSVCellGuardsFormulaAfterLeadingWhitespace(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"spaces before =", "  =1+1", "'  =1+1"},
		{"space and tab before @", " \t@x", "' �@x"},
		{"format character before =", " \u202E=1", "' �=1"},
		{"minus then space", "- 5", "'- 5"},
		{"interior = stays", "a=b", "a=b"},
		{"interior + stays", "1+1", "1+1"},
		{"leading spaces without formula stay", "  plain", "  plain"},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := csvCell(tt.in); got != tt.want {
				t.Errorf("csvCell(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestFocusCSVTagsOmitEmptyValues(t *testing.T) {
	_, recs := focusRecords(t, &analyze.Result{Rows: []analyze.Row{{Day: "2026-11-10", Tokens: 1}}})
	if got := recs[0]["Tags"]; got != "{}" {
		t.Errorf("Tags = %q, want {}", got)
	}
}
