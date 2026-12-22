package pricing

import (
	"math/big"
	"strings"
	"testing"
	"time"
)

const header = "version: t\ncurrency: USD\nunit: per_1m_tokens\nmodels:\n"

func mustParse(t *testing.T, models string) *Table {
	t.Helper()
	tbl, err := Parse([]byte(header + models))
	if err != nil {
		t.Fatal(err)
	}
	return tbl
}

func date(s string) time.Time {
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return d
}

func TestEmbeddedTableIsValid(t *testing.T) {
	tbl, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	e, ok := tbl.Lookup("anthropic", "claude-sonnet-5-5", date("2026-11-14"))
	if !ok {
		t.Fatal("claude-sonnet-5-5 not in embedded table")
	}
	for typ, want := range map[TokenType]string{Input: "2", Output: "10", CacheRead: "0.1", CacheWrite: "2.5", CacheWrite1h: "4", Reasoning: "10"} {
		r, ok := e.Rate(typ)
		if !ok || Decimal(r) != want {
			t.Errorf("%s rate = %v (ok=%v), want %s", typ, r, ok, want)
		}
	}
	if e.Source == "" {
		t.Error("embedded entries must name their source")
	}
}

// Anthropic charges 2x the input rate for writes to its 1-hour cache, on every model.
func TestEmbeddedAnthropicOneHourCacheWrites(t *testing.T) {
	tbl, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, es := range tbl.entries {
		for _, e := range es {
			if e.Provider != "anthropic" {
				continue
			}
			n++
			in, _ := e.Rate(Input)
			got, ok := e.Rate(CacheWrite1h)
			if want := new(big.Rat).Mul(in, big.NewRat(2, 1)); !ok || got.Cmp(want) != 0 {
				t.Errorf("%s cache_write_1h = %v (ok=%v), want %s", e.Ref(), got, ok, Decimal(want))
			}
		}
	}
	if n == 0 {
		t.Fatal("no anthropic entries in the embedded table")
	}
}

// Spot checks of the embedded rows; "-" is a rate the table leaves out.
func TestEmbeddedTableRows(t *testing.T) {
	tbl, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	if tbl.Version != "2026-12-22" || tbl.VerifiedOn != "2026-12-22" {
		t.Errorf("version %q verified on %q, want 2026-12-22 verified on 2026-12-22", tbl.Version, tbl.VerifiedOn)
	}
	for _, tt := range []struct {
		provider, model                      string
		input, output, cacheRead, cacheWrite string
	}{
		{"anthropic", "claude-fable-5-1", "10", "50", "0.25", "12.5"},
		{"anthropic", "claude-fable-5", "10", "50", "1", "12.5"}, // cache hits are 0.1x here, 0.025x only from 5.1
		{"anthropic", "claude-mythos-5", "10", "50", "1", "12.5"},
		{"anthropic", "claude-mythos-5-2", "8", "40", "0.2", "10"},
		{"anthropic", "claude-opus-5-6", "4", "20", "0.2", "5"},
		{"anthropic", "claude-sonnet-5-6", "2", "10", "0.1", "2.5"},
		{"anthropic", "claude-opus-5", "5", "25", "0.5", "6.25"},
		{"anthropic", "claude-opus-4", "15", "75", "1.5", "18.75"},
		{"anthropic", "claude-sonnet-5", "2", "10", "0.2", "2.5"},
		{"anthropic", "claude-sonnet-4", "3", "15", "0.3", "3.75"},
		{"openai", "gpt-6.2-astra", "8", "40", "0.4", "10"},
		{"openai", "gpt-6.2-sol", "2", "10", "0.1", "2.5"},
		{"openai", "gpt-6.3-astra", "8", "40", "0.4", "10"},
		{"openai", "gpt-6-sol", "2", "10", "0.2", "2.5"},
		{"openai", "gpt-5.6-luna", "0.2", "1.2", "0.02", "0.25"},
		{"openai", "gpt-5.2", "1.75", "14", "0.175", "-"},
	} {
		e, ok := tbl.Lookup(tt.provider, tt.model, date("2026-12-06"))
		if !ok || !e.IsFor(tt.model) {
			t.Errorf("%s/%s not in the embedded table", tt.provider, tt.model)
			continue
		}
		for typ, want := range map[TokenType]string{Input: tt.input, Output: tt.output, CacheRead: tt.cacheRead, CacheWrite: tt.cacheWrite} {
			got := "-"
			if r, ok := e.Rate(typ); ok {
				got = Decimal(r)
			}
			if got != want {
				t.Errorf("%s/%s %s = %s, want %s", tt.provider, tt.model, typ, got, want)
			}
		}
	}
}

func TestLookup(t *testing.T) {
	tbl := mustParse(t, `
  - {provider: openai, model: gpt-x, input: 1}
  - {provider: openai, model: gpt-x, effective_from: 2026-03-01, input: 2}
  - {provider: openai, model: gpt-x, effective_from: 2026-06-01, input: 3}
  - {provider: openai, model: gpt-x-2026-01-15, input: 9}
  - {provider: openai, model: future, effective_from: 2027-01-01, input: 5}
`)
	tests := []struct {
		name, provider, model, day string
		wantRef                    string // "" = not found
	}{
		{"undated entry applies before the first change", "openai", "gpt-x", "2026-02-28", "openai/gpt-x"},
		{"change applies on its effective day", "openai", "gpt-x", "2026-03-01", "openai/gpt-x@2026-03-01"},
		{"latest effective entry wins", "openai", "gpt-x", "2026-12-31", "openai/gpt-x@2026-06-01"},
		{"exact snapshot entry beats the undated model", "openai", "gpt-x-2026-01-15", "2026-12-31", "openai/gpt-x-2026-01-15"},
		{"dashed snapshot date falls back to the model", "openai", "gpt-x-2025-08-07", "2026-04-01", "openai/gpt-x@2026-03-01"},
		{"compact snapshot date falls back to the model", "openai", "gpt-x-20250929", "2026-04-01", "openai/gpt-x@2026-03-01"},
		{"lookup ignores case and surrounding space", " OpenAI ", "GPT-X", "2026-01-01", "openai/gpt-x"},
		{"other provider does not match", "azure.ai.openai", "gpt-x", "2026-04-01", ""},
		{"non-date suffix is not stripped", "openai", "gpt-x-mini", "2026-04-01", ""},
		{"price not yet effective is not used", "openai", "future", "2026-12-31", ""},
		{"unknown model", "openai", "nope", "2026-04-01", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, ok := tbl.Lookup(tt.provider, tt.model, date(tt.day))
			got := ""
			if ok {
				got = e.Ref()
			}
			if got != tt.wantRef {
				t.Errorf("Lookup = %q, want %q", got, tt.wantRef)
			}
		})
	}
}

func TestRateFallback(t *testing.T) {
	tbl := mustParse(t, "  - {provider: p, model: m, input: 1, output: 4}\n  - {provider: p, model: r, output: 4, reasoning: 6}\n")
	m, _ := tbl.Lookup("p", "m", time.Time{})
	if r, ok := m.Rate(Reasoning); !ok || Decimal(r) != "4" {
		t.Errorf("reasoning should fall back to output, got %v %v", r, ok)
	}
	for _, typ := range []TokenType{CacheRead, CacheWrite} {
		if _, ok := m.Rate(typ); ok {
			t.Errorf("%s must not fall back to another rate", typ)
		}
	}
	r, _ := tbl.Lookup("p", "r", time.Time{})
	if rate, _ := r.Rate(Reasoning); Decimal(rate) != "6" {
		t.Errorf("explicit reasoning rate = %s, want 6", Decimal(rate))
	}
	if _, ok := r.Rate(Input); ok {
		t.Error("input has no rate and must report so")
	}
}

func TestCostIsExact(t *testing.T) {
	tests := []struct {
		tokens int64
		rate   string
		want   string
	}{
		{1_000_000, "2.50", "2.5"},
		{1, "0.075", "0.000000075"},
		{3, "0.1", "0.0000003"},
		{0, "10", "0"},
		{9_000_000_000_000, "75", "675000000"},
		{123_456_789, "0.0375", "4.6296295875"},
	}
	for _, tt := range tests {
		rate, err := ParseDecimal(tt.rate)
		if err != nil {
			t.Fatal(err)
		}
		if got := Decimal(Cost(tt.tokens, rate)); got != tt.want {
			t.Errorf("Cost(%d, %s) = %s, want %s", tt.tokens, tt.rate, got, tt.want)
		}
	}
	// 0.1 + 0.2 must be exactly 0.3: this is why prices are not floats.
	a, _ := ParseDecimal("0.1")
	b, _ := ParseDecimal("0.2")
	if got := Decimal(new(big.Rat).Add(a, b)); got != "0.3" {
		t.Errorf("0.1 + 0.2 = %s", got)
	}
}

func TestParseDecimalRejects(t *testing.T) {
	for _, bad := range []string{"", "-1", "+1", "1e3", "1/3", ".5", "1.", "abc", "1,5", "0x10", "NaN"} {
		if _, err := ParseDecimal(bad); err == nil {
			t.Errorf("ParseDecimal(%q): want error", bad)
		}
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct{ name, doc, want string }{
		{"missing version", "currency: USD\nunit: per_1m_tokens\n", "version is required"},
		{"wrong currency", "version: t\ncurrency: EUR\nunit: per_1m_tokens\n", "currency must be USD"},
		{"wrong unit", "version: t\ncurrency: USD\nunit: per_1k_tokens\n", "unit must be per_1m_tokens"},
		{"unknown field", header + "  - {provider: p, model: m, input: 1, inptu: 2}\n", "inptu"},
		{"negative price", header + "  - {provider: p, model: m, input: -1}\n", "plain non-negative decimal"},
		{"non-numeric price", header + "  - {provider: p, model: m, input: free}\n", "plain non-negative decimal"},
		{"no prices", header + "  - {provider: p, model: m}\n", "models[0]: no prices"},
		{"missing model", header + "  - {provider: p, input: 1}\n", "provider and model are required"},
		{"bad date", header + "  - {provider: p, model: m, input: 1, effective_from: 01/02/2026}\n", "YYYY-MM-DD"},
		{"duplicate entry", header + "  - {provider: p, model: m, input: 1}\n  - {provider: P, model: M, input: 2}\n", "duplicate entry"},
		{"not yaml", "{{{", "parse price table"},
		{"blank version", "version: \" \"\ncurrency: USD\nunit: per_1m_tokens\n" + "models:\n  - {provider: p, model: m, input: 1}\n", "version is required"},
		{"no models", "version: t\ncurrency: USD\nunit: per_1m_tokens\n", "no models"},
		{"empty models", header + "  []\n", "no models"},
		{"rate above the cap", header + "  - {provider: p, model: m, input: 10000.01}\n", "above 10000"},
		{"alias", header + "  - &a {provider: p, model: m, input: 1}\n  - {<<: *a, model: n}\n", "aliases are not supported"},
		{"second document", header + "  - {provider: p, model: m, input: 1}\n---\nversion: x\n", "multiple YAML documents"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.doc))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestMergeLayersWithoutMutating(t *testing.T) {
	base := mustParse(t, "  - {provider: p, model: m, input: 1}\n  - {provider: p, model: keep, input: 7}\n")
	over := mustParse(t, "  - {provider: p, model: m, input: 5}\n  - {provider: p, model: m, effective_from: 2026-06-01, input: 6}\n  - {provider: p, model: new, input: 9}\n")
	merged := base.Merge(over)

	rate := func(tbl *Table, model, day string) string {
		e, ok := tbl.Lookup("p", model, date(day))
		if !ok {
			return "none"
		}
		r, _ := e.Rate(Input)
		return Decimal(r)
	}
	for _, tt := range []struct{ model, day, want string }{
		{"m", "2026-01-01", "5"}, {"m", "2026-07-01", "6"}, {"keep", "2026-01-01", "7"}, {"new", "2026-01-01", "9"},
	} {
		if got := rate(merged, tt.model, tt.day); got != tt.want {
			t.Errorf("merged %s on %s = %s, want %s", tt.model, tt.day, got, tt.want)
		}
	}
	if got := rate(base, "m", "2026-07-01"); got != "1" {
		t.Errorf("Merge mutated the base table: m = %s", got)
	}
	if rate(base, "new", "2026-01-01") != "none" {
		t.Error("Merge added an entry to the base table")
	}
	if merged.Version != "t+t" {
		t.Errorf("merged version = %q", merged.Version)
	}
}

func TestDecimalIsExactAtAnyPrecision(t *testing.T) {
	tests := []struct{ in, want string }{
		{"0", "0"},
		{"10", "10"},
		{"12.50", "12.5"},
		{"0.0000000000000000000001", "0.0000000000000000000001"}, // 22 places: more than float formatting keeps
		{"123456789.000000000000000000000125", "123456789.000000000000000000000125"},
	}
	for _, tt := range tests {
		r, err := ParseDecimal(tt.in)
		if err != nil {
			t.Fatal(err)
		}
		if got := Decimal(r); got != tt.want {
			t.Errorf("Decimal(%s) = %s, want %s", tt.in, got, tt.want)
		}
	}
	if got := Decimal(big.NewRat(-5, 4)); got != "-1.25" {
		t.Errorf("Decimal(-5/4) = %s", got)
	}
	// 1/3 does not terminate: rounded, never an endless or empty string.
	if got := Decimal(big.NewRat(1, 3)); got != "0.333333333333333333" {
		t.Errorf("Decimal(1/3) = %s", got)
	}
	// A rate finer than a millionth of a cent still prices exactly.
	rate, _ := ParseDecimal("0.0000000000001")
	if got := Decimal(Cost(1, rate)); got != "0.0000000000000000001" {
		t.Errorf("tiny cost = %s", got)
	}
}

func TestBaseModelAndIsFor(t *testing.T) {
	for in, want := range map[string]string{
		"GPT-X-2025-08-07": "gpt-x", "claude-y-20250929": "claude-y", "gpt-x": "gpt-x", "o3-2025": "o3-2025", " m1 ": "m1",
		"claude-y@20250929": "claude-y", "model-12345678": "model-12345678", "m-20251399": "m-20251399",
		"m-2025-13-01": "m-2025-13-01", "m-19991231": "m-19991231", "m@2025-09-29": "m@2025-09-29",
	} {
		if got := BaseModel(in); got != want {
			t.Errorf("BaseModel(%q) = %q, want %q", in, got, want)
		}
	}
	tbl := mustParse(t, "  - {provider: p, model: m, input: 1}\n")
	e, ok := tbl.Lookup("p", "m-20250101", time.Time{})
	if !ok || e.IsFor("m-20250101") || !e.IsFor("M") {
		t.Errorf("IsFor must tell the exact model from a snapshot priced through its base (ok=%v)", ok)
	}
}

func TestRateReturnsACopy(t *testing.T) {
	tbl := mustParse(t, "  - {provider: p, model: m, input: 3}\n")
	e, _ := tbl.Lookup("p", "m", time.Time{})
	r, _ := e.Rate(Input)
	r.SetInt64(999)
	if again, _ := e.Rate(Input); Decimal(again) != "3" {
		t.Errorf("changing a returned rate changed the table: %s", Decimal(again))
	}
}

func TestParseAcceptsZeroAndTheCap(t *testing.T) {
	tbl := mustParse(t, "  - {provider: p, model: m, input: 0, output: 10000}\n")
	e, _ := tbl.Lookup("p", "m", time.Time{})
	in, _ := e.Rate(Input)
	out, _ := e.Rate(Output)
	if Decimal(in) != "0" || Decimal(out) != "10000" {
		t.Errorf("rates = %s, %s; want 0, 10000", Decimal(in), Decimal(out))
	}
}

// Errors name the line or entry, never what the file wrote there.
func TestParseErrorsDoNotQuoteTheFile(t *testing.T) {
	const canary = "c4n4ry"
	for name, doc := range map[string]string{
		"currency":       "version: t\ncurrency: " + canary + "\nunit: per_1m_tokens\n",
		"unit":           "version: t\ncurrency: USD\nunit: " + canary + "\n",
		"price":          header + "  - {provider: p, model: m, input: " + canary + "}\n",
		"effective_from": header + "  - {provider: p, model: m, input: 1, effective_from: " + canary + "}\n",
		"no prices":      header + "  - {provider: p, model: " + canary + "}\n",
		"duplicate":      header + "  - {provider: p, model: " + canary + ", input: 1}\n  - {provider: p, model: " + canary + ", input: 2}\n",
	} {
		_, err := Parse([]byte(doc))
		if err == nil || strings.Contains(err.Error(), canary) {
			t.Errorf("%s: err = %v, want an error without the file's text", name, err)
		}
	}
}

// An undated --prices entry is the user's price for every day, so it replaces the embedded
// entries of that model, dated ones included; dated user entries layer by date.
func TestMergeUndatedEntryReplacesAllEntriesOfItsModel(t *testing.T) {
	base := mustParse(t, "  - {provider: p, model: m, input: 1}\n  - {provider: p, model: m, effective_from: 2026-06-01, input: 2}\n"+
		"  - {provider: p, model: d, input: 1}\n  - {provider: p, model: d, effective_from: 2026-06-01, input: 2}\n")
	over := mustParse(t, "  - {provider: p, model: m, input: 5}\n  - {provider: p, model: d, effective_from: 2026-09-01, input: 7}\n")

	merged := base.Merge(over)

	for _, tt := range []struct{ model, day, want string }{
		{"m", "2026-01-01", "5"}, {"m", "2026-07-01", "5"},
		{"d", "2026-01-01", "1"}, {"d", "2026-07-01", "2"}, {"d", "2026-10-01", "7"},
	} {
		e, ok := merged.Lookup("p", tt.model, date(tt.day))
		if !ok {
			t.Fatalf("%s on %s: not found", tt.model, tt.day)
		}
		if r, _ := e.Rate(Input); Decimal(r) != tt.want {
			t.Errorf("%s on %s = %s, want %s", tt.model, tt.day, Decimal(r), tt.want)
		}
	}
}

func TestLongContextOver(t *testing.T) {
	tbl, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	for model, want := range map[[2]string]int64{
		{"anthropic", "claude-haiku-5-5"}: 100_000, {"anthropic", "claude-sonnet-5-5"}: 0,
		{"openai", "gpt-5.4"}: 272_000, {"openai", "gpt-5.4-mini"}: 0,
	} {
		e, ok := tbl.Lookup(model[0], model[1], time.Now())
		if !ok || e.LongContextOver != want {
			t.Errorf("%v: found %t, long context over %d, want %d", model, ok, e.LongContextOver, want)
		}
	}
	doc := "version: v\ncurrency: USD\nunit: per_1m_tokens\nmodels:\n  - {provider: p, model: m, input: 1, long_context_over: -1}\n"
	if _, err := Parse([]byte(doc)); err == nil {
		t.Error("a negative long_context_over was accepted")
	}
}
