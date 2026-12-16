package output

import (
	"bytes"
	"encoding/json"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/alexremn/spendd/internal/analyze"
	"github.com/alexremn/spendd/internal/attribution"
	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

// sampleResult has one priced row of a known team and one unpriced, unassigned row.
func sampleResult() *analyze.Result {
	return &analyze.Result{
		Rows: []analyze.Row{
			{
				Day: "2026-11-10", Team: "payments", Service: "checkout-api", K8sNamespace: "payments",
				Environment: "prod", Provider: "anthropic", Model: "claude-sonnet-5-5",
				TokenType: pricing.Input, Tokens: 80000, Cost: big.NewRat(16, 100),
				PriceRef: "anthropic/claude-sonnet-5-5", Signal: analyze.SignalSpans,
			},
			{
				Day: "2026-11-11", Team: attribution.Unassigned, Unassigned: true, Service: "lab", Provider: "groq",
				Model: "llama", TokenType: pricing.Output, Tokens: 60000, Signal: analyze.SignalSpans,
			},
		},
		Counting:          analyze.Counting{SpansSeen: 9, SpansCounted: 2, DuplicateSpans: 1},
		Warnings:          []string{"UNPRICED groq/llama: 60000 tokens have no cost"},
		Start:             time.Date(2026, 11, 10, 10, 0, 3, 0, time.UTC),
		End:               time.Date(2026, 11, 11, 10, 0, 0, 500, time.UTC),
		PriceTableVersion: "2026-11-14",
	}
}

func renderJSON(t *testing.T, r *analyze.Result) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := JSON(&buf, r); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if !json.Valid(buf.Bytes()) {
		t.Fatalf("JSON output is not valid JSON:\n%s", buf.Bytes())
	}
	return buf.Bytes()
}

// objectKeys returns the keys of the JSON object raw in document order.
func objectKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not a JSON object: %s", raw)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("read key: %v", err)
		}
		keys = append(keys, tok.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatalf("read value of %v: %v", tok, err)
		}
	}
	return keys
}

// snakeCase converts a Go field name such as "SpansNotSelected" to "spans_not_selected".
func snakeCase(name string) string {
	var b strings.Builder
	for i, r := range name {
		if unicode.IsUpper(r) && i > 0 {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func TestJSONFieldSetAndOrder(t *testing.T) {
	out := renderJSON(t, sampleResult())
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(doc["rows"], &rows); err != nil || len(rows) != 2 {
		t.Fatalf("rows: %v (%d rows)", err, len(rows))
	}

	// Built from analyze.Counting by reflection: a counter added there without a JSON field
	// (or with a differently spelled one) fails here.
	var counting []string
	ct := reflect.TypeFor[analyze.Counting]()
	for i := range ct.NumField() {
		counting = append(counting, snakeCase(ct.Field(i).Name))
	}

	tests := []struct {
		name string
		raw  []byte
		want []string
	}{
		{"top level", out, []string{"schema_version", "kind", "semconv", "pricing", "window", "totals", "counting", "cost_check", "rows", "warnings"}},
		{"cost check", doc["cost_check"], []string{"calls", "differing_calls", "unpriced_calls", "reported_cost_usd", "priced_cost_usd"}},
		{"semconv", doc["semconv"], []string{"repository", "ref", "schema_url", "stability", "deprecated_names_accepted"}},
		{"pricing", doc["pricing"], []string{"table_version", "currency", "unit"}},
		{"window", doc["window"], []string{"start", "end"}},
		{"totals", doc["totals"], []string{"tokens", "cost_usd", "unpriced_tokens", "unassigned_cost_usd"}},
		{"counting", doc["counting"], counting},
		{"priced row", rows[0], []string{"day", "team", "unassigned", "service", "service_namespace", "k8s_namespace", "environment", "provider", "model", "token_type", "tokens", "cost_usd", "unpriced", "price_ref", "signal"}},
		{"unpriced row", rows[1], []string{"day", "team", "unassigned", "service", "service_namespace", "k8s_namespace", "environment", "provider", "model", "token_type", "tokens", "cost_usd", "unpriced", "price_ref", "signal"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := objectKeys(t, tt.raw); !slices.Equal(got, tt.want) {
				t.Errorf("keys\n got %v\nwant %v", got, tt.want)
			}
		})
	}
}

// decoded mirrors the JSON document with pointers, so a null is distinguishable from "".
type decoded struct {
	SchemaVersion string `json:"schema_version"`
	Kind          string `json:"kind"`
	Semconv       struct {
		Repository string   `json:"repository"`
		Ref        string   `json:"ref"`
		SchemaURL  string   `json:"schema_url"`
		Stability  string   `json:"stability"`
		Deprecated []string `json:"deprecated_names_accepted"`
	} `json:"semconv"`
	Pricing map[string]string  `json:"pricing"`
	Window  map[string]*string `json:"window"`
	Totals  struct {
		Tokens         int64  `json:"tokens"`
		CostUSD        string `json:"cost_usd"`
		UnpricedTokens int64  `json:"unpriced_tokens"`
		UnassignedCost string `json:"unassigned_cost_usd"`
	} `json:"totals"`
	Counting map[string]int `json:"counting"`
	Rows     []struct {
		Model      string  `json:"model"`
		Unassigned bool    `json:"unassigned"`
		Tokens     int64   `json:"tokens"`
		CostUSD    *string `json:"cost_usd"`
		Unpriced   bool    `json:"unpriced"`
		PriceRef   *string `json:"price_ref"`
	} `json:"rows"`
	Warnings []string `json:"warnings"`
}

func decode(t *testing.T, out []byte) decoded {
	t.Helper()
	var d decoded
	if err := json.Unmarshal(out, &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return d
}

func TestJSONValues(t *testing.T) {
	out := renderJSON(t, sampleResult())
	d := decode(t, out)

	if d.SchemaVersion != "spendd/v1alpha1" || d.Kind != "analysis" {
		t.Errorf("schema_version %q kind %q", d.SchemaVersion, d.Kind)
	}
	if d.Semconv.Ref != source.SemconvRef || d.Semconv.SchemaURL != source.SemconvSchemaURL ||
		d.Semconv.Repository != source.SemconvRepository || d.Semconv.Stability != "development" ||
		!slices.Equal(d.Semconv.Deprecated, source.DeprecatedNames) {
		t.Errorf("semconv = %+v", d.Semconv)
	}
	if want := map[string]string{"table_version": "2026-11-14", "currency": "USD", "unit": "per_1m_tokens"}; !reflect.DeepEqual(d.Pricing, want) {
		t.Errorf("pricing = %v, want %v", d.Pricing, want)
	}
	if s, e := d.Window["start"], d.Window["end"]; s == nil || *s != "2026-11-10T10:00:03Z" || e == nil || *e != "2026-11-11T10:00:00.0000005Z" {
		t.Errorf("window = %v .. %v", s, e)
	}
	if tt := d.Totals; tt.Tokens != 140000 || tt.CostUSD != "0.16" || tt.UnpricedTokens != 60000 || tt.UnassignedCost != "0" {
		t.Errorf("totals = %+v", tt)
	}
	if d.Counting["spans_seen"] != 9 || d.Counting["spans_counted"] != 2 || d.Counting["duplicate_spans"] != 1 {
		t.Errorf("counting = %v", d.Counting)
	}

	priced, unpriced := d.Rows[0], d.Rows[1]
	if priced.CostUSD == nil || *priced.CostUSD != "0.16" || priced.Unpriced || priced.PriceRef == nil || *priced.PriceRef != "anthropic/claude-sonnet-5-5" {
		t.Errorf("priced row = %+v", priced)
	}
	if unpriced.CostUSD != nil || !unpriced.Unpriced || unpriced.PriceRef != nil {
		t.Errorf("unpriced row: cost_usd and price_ref must be null and unpriced true, got %+v", unpriced)
	}
	if priced.Unassigned || !unpriced.Unassigned {
		t.Errorf("unassigned = %v, %v; want false for the payments row and true for the lab row", priced.Unassigned, unpriced.Unassigned)
	}
	if !bytes.Contains(out, []byte(`"cost_usd": null`)) {
		t.Errorf("unpriced cost is not written as null:\n%s", out)
	}
	if !bytes.HasSuffix(out, []byte("}\n")) || !bytes.Contains(out, []byte("\n  \"kind\"")) {
		t.Errorf("want 2-space indentation and a trailing newline:\n%s", out)
	}
}

func TestJSONEmptyResult(t *testing.T) {
	out := renderJSON(t, &analyze.Result{PriceTableVersion: "v"})
	for _, want := range []string{`"rows": []`, `"warnings": []`, `"start": null`, `"end": null`, `"cost_usd": "0"`, `"unassigned_cost_usd": "0"`} {
		if !bytes.Contains(out, []byte(want)) {
			t.Errorf("empty result: missing %s in\n%s", want, out)
		}
	}
}

func TestJSONExactMoney(t *testing.T) {
	r := &analyze.Result{Rows: []analyze.Row{{
		Day: "2026-11-10", Team: "t", Provider: "p", Model: "m", TokenType: pricing.Input,
		Tokens: 3, Cost: pricing.Cost(3, big.NewRat(1, 10)), PriceRef: "p/m",
	}}}
	d := decode(t, renderJSON(t, r))
	// float64 formatting would give 3e-07.
	if got := *d.Rows[0].CostUSD; got != "0.0000003" {
		t.Errorf("cost_usd = %q, want 0.0000003", got)
	}
	if d.Totals.CostUSD != "0.0000003" {
		t.Errorf("totals.cost_usd = %q", d.Totals.CostUSD)
	}
}

func TestJSONEscapesUntrustedStrings(t *testing.T) {
	r := sampleResult()
	r.Rows[0].Model = "evil\x1b[2J\"},{\"x\":\"<script>"
	r.Warnings = []string{"bell\a"}
	out := renderJSON(t, r)
	if bytes.ContainsAny(out, "\x1b\a<") {
		t.Errorf("raw control or HTML characters in output:\n%q", out)
	}
	if d := decode(t, out); d.Rows[0].Model != r.Rows[0].Model || d.Warnings[0] != "bell\a" {
		t.Errorf("value did not round-trip: %q, %q", d.Rows[0].Model, d.Warnings[0])
	}
}

// TestRowsKeepResultOrder: JSON and CSV must not re-sort; analyze owns the order.
func TestRowsKeepResultOrder(t *testing.T) {
	r := sampleResult()
	r.Rows[0], r.Rows[1] = r.Rows[1], r.Rows[0] // later day first
	want := []string{r.Rows[0].Model, r.Rows[1].Model}

	d := decode(t, renderJSON(t, r))
	if got := []string{d.Rows[0].Model, d.Rows[1].Model}; !slices.Equal(got, want) {
		t.Errorf("json row order %v, want %v", got, want)
	}
	_, recs := focusRecords(t, r)
	if got := []string{recs[0]["x_GenAiModel"], recs[1]["x_GenAiModel"]}; !slices.Equal(got, want) {
		t.Errorf("csv row order %v, want %v", got, want)
	}
}
