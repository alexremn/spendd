package analyze

import (
	"strings"
	"testing"
	"time"

	"github.com/alexremn/spendd/internal/attribution"
	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

const testPrices = `
version: test
currency: USD
unit: per_1m_tokens
models:
  - {provider: openai, model: gpt-test, input: 2, output: 10, cache_read: 0.5}
  - {provider: openai, model: gpt-test, effective_from: 2026-06-01, input: 4, output: 20, cache_read: 1, cache_write: 5, reasoning: 30}
`

var (
	day1 = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	day2 = time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	svcA = source.Resource{ServiceName: "a", K8sNamespace: "ns-a"}
	svcB = source.Resource{ServiceName: "b", K8sNamespace: "ns-b"}
)

func prices(t *testing.T) *pricing.Table {
	t.Helper()
	p, err := pricing.Parse([]byte(testPrices))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func id(n byte) [8]byte { return [8]byte{n} }

// span builds a usage span in trace 1.
func span(n, parent byte, op string, in, out int64) source.Span {
	return source.Span{
		Link:     source.Link{Trace: [16]byte{1}, Span: id(n), Parent: id(parent)},
		Resource: svcA, Operation: op, Provider: "openai", ResponseModel: "gpt-test",
		End: day1, Tokens: source.Tokens{Input: in, Output: out},
	}
}

func batch(spans ...source.Span) *source.Batch {
	b := &source.Batch{Spans: spans}
	for _, s := range spans {
		b.Links = append(b.Links, s.Link)
	}
	b.Stats.SpansSeen = len(spans)
	return b
}

// tokensByType sums row tokens per token type.
func tokensByType(rows []Row) map[pricing.TokenType]int64 {
	m := map[pricing.TokenType]int64{}
	for _, r := range rows {
		m[r.TokenType] += r.Tokens
	}
	return m
}

func run(t *testing.T, b *source.Batch, opts Options) *Result {
	t.Helper()
	if opts.Prices == nil {
		opts.Prices = prices(t)
	}
	res, err := Run(b, opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestCountOnce(t *testing.T) {
	withResponse := func(s source.Span, id string) source.Span { s.ResponseID = id; return s }
	inTrace := func(s source.Span, trace byte) source.Span { s.Trace = [16]byte{trace}; return s }

	tests := []struct {
		name      string
		batch     *source.Batch
		wantInput int64
		want      Counting // only the fields under test are compared
	}{
		{
			name:      "plain leaf spans are all counted",
			batch:     batch(span(1, 0, "chat", 100, 10), span(2, 0, "chat", 200, 20)),
			wantInput: 300,
			want:      Counting{UsageSpans: 2, SpansCounted: 2},
		},
		{
			name:      "re-delivered span is counted once",
			batch:     batch(span(1, 0, "chat", 100, 10), span(1, 0, "chat", 100, 10), span(1, 0, "chat", 100, 10)),
			wantInput: 100,
			want:      Counting{UsageSpans: 1, SpansCounted: 1, DuplicateSpans: 2},
		},
		{
			name:      "same span id in another trace is a different span",
			batch:     batch(span(1, 0, "chat", 100, 10), inTrace(span(1, 0, "chat", 100, 10), 2)),
			wantInput: 200,
			want:      Counting{UsageSpans: 2, SpansCounted: 2},
		},
		{
			name:      "agent parent with cumulative usage is skipped",
			batch:     batch(span(1, 0, "invoke_agent", 300, 30), span(2, 1, "chat", 100, 10), span(3, 1, "chat", 200, 20)),
			wantInput: 300,
			want:      Counting{UsageSpans: 3, SpansCounted: 2, AggregateSpans: 1},
		},
		{
			name:      "fetch_response never counts",
			batch:     batch(span(1, 0, "fetch_response", 100, 10)),
			wantInput: 0,
			want:      Counting{UsageSpans: 1, AggregateSpans: 1},
		},
		{
			name:      "framework span wrapping an SDK span is skipped",
			batch:     batch(span(1, 0, "chat", 100, 10), span(2, 1, "chat", 100, 10)),
			wantInput: 100,
			want:      Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1},
		},
		{
			name: "wrapper is found through a non-GenAI span in between",
			batch: func() *source.Batch {
				b := batch(span(1, 0, "chat", 100, 10), span(3, 2, "chat", 100, 10))
				b.Links = append(b.Links, source.Link{Trace: [16]byte{1}, Span: id(2), Parent: id(1)})
				return b
			}(),
			wantInput: 100,
			want:      Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1},
		},
		{
			name:      "nested wrappers: only the deepest span counts",
			batch:     batch(span(1, 0, "", 100, 10), span(2, 1, "", 100, 10), span(3, 2, "chat", 100, 10)),
			wantInput: 100,
			want:      Counting{UsageSpans: 3, SpansCounted: 1, WrapperSpans: 2},
		},
		{
			name:      "siblings under a non-usage parent both count",
			batch:     batch(span(2, 1, "chat", 100, 10), span(3, 1, "chat", 200, 20)),
			wantInput: 300,
			want:      Counting{UsageSpans: 2, SpansCounted: 2},
		},
		{
			name:      "legacy span without operation name counts",
			batch:     batch(span(1, 0, "", 100, 10)),
			wantInput: 100,
			want:      Counting{UsageSpans: 1, SpansCounted: 1},
		},
		{
			name:      "same response id reported by two spans counts once",
			batch:     batch(withResponse(span(1, 0, "chat", 100, 10), "r1"), withResponse(inTrace(span(2, 0, "chat", 100, 10), 2), "r1")),
			wantInput: 100,
			want:      Counting{UsageSpans: 2, SpansCounted: 1, DuplicateResponses: 1},
		},
		{
			name:      "application retries with distinct responses are all billed",
			batch:     batch(withResponse(span(1, 0, "chat", 100, 10), "r1"), withResponse(span(2, 0, "chat", 100, 10), "r2")),
			wantInput: 200,
			want:      Counting{UsageSpans: 2, SpansCounted: 2},
		},
		{
			name:      "self-parented span is not its own wrapper",
			batch:     batch(span(1, 1, "chat", 100, 10)),
			wantInput: 100,
			want:      Counting{UsageSpans: 1, SpansCounted: 1},
		},
		{
			name:      "parent cycle terminates and counts once",
			batch:     batch(span(1, 2, "chat", 100, 10), span(2, 1, "chat", 100, 10)),
			wantInput: 100,
			want:      Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{})
			if got := tokensByType(res.Rows)[pricing.Input]; got != tt.wantInput {
				t.Errorf("input tokens = %d, want %d", got, tt.wantInput)
			}
			got := res.Counting
			got.SpansSeen = 0
			if got != tt.want {
				t.Errorf("counting = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestBillableSplit(t *testing.T) {
	tests := []struct {
		name          string
		tokens        source.Tokens
		want          map[pricing.TokenType]int64
		wantExclusive int
	}{
		{
			name:   "cached and reasoning are subtracted from their totals",
			tokens: source.Tokens{Input: 1000, Output: 500, CacheRead: 600, CacheWrite: 100, Reasoning: 200},
			want: map[pricing.TokenType]int64{
				pricing.Input: 300, pricing.CacheRead: 600, pricing.CacheWrite: 100, pricing.Output: 300, pricing.Reasoning: 200,
			},
		},
		{
			name:   "fully cached input leaves no uncached input row",
			tokens: source.Tokens{Input: 600, Output: 10, CacheRead: 600},
			want:   map[pricing.TokenType]int64{pricing.CacheRead: 600, pricing.Output: 10},
		},
		{
			name:          "exclusive input total is kept as-is and flagged",
			tokens:        source.Tokens{Input: 100, Output: 10, CacheRead: 600},
			want:          map[pricing.TokenType]int64{pricing.Input: 100, pricing.CacheRead: 600, pricing.Output: 10},
			wantExclusive: 1,
		},
		{
			name:          "exclusive output total is kept as-is and flagged",
			tokens:        source.Tokens{Input: 100, Output: 10, Reasoning: 50},
			want:          map[pricing.TokenType]int64{pricing.Input: 100, pricing.Output: 10, pricing.Reasoning: 50},
			wantExclusive: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := span(1, 0, "chat", 0, 0)
			s.Tokens = tt.tokens
			res := run(t, batch(s), Options{})
			got := tokensByType(res.Rows)
			if len(got) != len(tt.want) {
				t.Fatalf("token types = %v, want %v", got, tt.want)
			}
			for typ, n := range tt.want {
				if got[typ] != n {
					t.Errorf("%s = %d, want %d", typ, got[typ], n)
				}
			}
			if res.Counting.ExclusiveTotals != tt.wantExclusive {
				t.Errorf("ExclusiveTotals = %d, want %d", res.Counting.ExclusiveTotals, tt.wantExclusive)
			}
		})
	}
}

func TestPricingByEffectiveDate(t *testing.T) {
	early := span(1, 0, "chat", 1_000_000, 0)
	late := span(2, 0, "chat", 1_000_000, 0)
	late.End = day2
	res := run(t, batch(early, late), Options{})

	if len(res.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(res.Rows))
	}
	for i, want := range []struct{ day, cost, ref string }{
		{"2026-03-01", "2", "openai/gpt-test"},
		{"2026-07-01", "4", "openai/gpt-test@2026-06-01"},
	} {
		r := res.Rows[i]
		if r.Day != want.day || pricing.Decimal(r.Cost) != want.cost || r.PriceRef != want.ref {
			t.Errorf("row %d = %s %s %s, want %+v", i, r.Day, pricing.Decimal(r.Cost), r.PriceRef, want)
		}
	}
}

func TestUnpricedIsNeverZero(t *testing.T) {
	unknown := span(1, 0, "chat", 100, 10)
	unknown.ResponseModel = "mystery-model"
	// The early price entry has no cache_write rate.
	noRate := span(2, 0, "chat", 100, 0)
	noRate.Tokens.CacheWrite = 40
	nameless := span(3, 0, "chat", 7, 0)
	nameless.Provider, nameless.ResponseModel = "", ""

	res := run(t, batch(unknown, noRate, nameless), Options{})
	var unpriced int64
	for _, r := range res.Rows {
		if r.Cost == nil {
			unpriced += r.Tokens
			if r.PriceRef != "" {
				t.Errorf("unpriced row has a price ref: %+v", r)
			}
		} else if r.Cost.Sign() == 0 {
			t.Errorf("priced row with zero cost: %+v", r)
		}
	}
	if want := int64(100 + 10 + 40 + 7); unpriced != want {
		t.Errorf("unpriced tokens = %d, want %d", unpriced, want)
	}
	if got := res.Totals().UnpricedTokens; got != unpriced {
		t.Errorf("Totals().UnpricedTokens = %d, want %d", got, unpriced)
	}
	joined := strings.Join(res.Warnings, "\n")
	for _, want := range []string{
		"UNPRICED openai/mystery-model: 110 tokens",
		"UNPRICED openai/gpt-test: 40 tokens have no cost (no cache_write rate",
		"UNPRICED (unknown)/(unknown): 7 tokens",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings missing %q in:\n%s", want, joined)
		}
	}
}

func TestReasoningFallsBackToOutputRate(t *testing.T) {
	s := span(1, 0, "chat", 0, 1_000_000)
	s.Tokens.Reasoning = 1_000_000
	res := run(t, batch(s), Options{})
	if len(res.Rows) != 1 || res.Rows[0].TokenType != pricing.Reasoning || pricing.Decimal(res.Rows[0].Cost) != "10" {
		t.Fatalf("rows = %+v, want one reasoning row costing 10", res.Rows)
	}
}

func TestModelPrefersResponseModel(t *testing.T) {
	s := span(1, 0, "chat", 10, 0)
	s.RequestModel, s.ResponseModel = "alias", "gpt-test"
	requestOnly := span(2, 0, "chat", 10, 0)
	requestOnly.RequestModel, requestOnly.ResponseModel = "gpt-test", ""
	res := run(t, batch(s, requestOnly), Options{})
	if len(res.Rows) != 1 || res.Rows[0].Model != "gpt-test" || res.Rows[0].Tokens != 20 {
		t.Fatalf("rows = %+v, want one gpt-test row with 20 tokens", res.Rows)
	}
}

func TestTeamsAndTotals(t *testing.T) {
	teams, err := attribution.Parse([]byte("version: 1\nteams:\n  - name: alpha\n    match:\n      - k8s.namespace.name: ns-a\n"))
	if err != nil {
		t.Fatal(err)
	}
	a := span(1, 0, "chat", 1_000_000, 0)
	b := span(2, 0, "chat", 500_000, 0)
	b.Resource = svcB
	res := run(t, batch(a, b), Options{Teams: teams})

	if res.Rows[0].Team != attribution.Unassigned || res.Rows[1].Team != "alpha" {
		t.Fatalf("teams = %q, %q; want unassigned first, then alpha", res.Rows[0].Team, res.Rows[1].Team)
	}
	tot := res.Totals()
	if tot.Tokens != 1_500_000 || pricing.Decimal(tot.Cost) != "3" || pricing.Decimal(tot.UnassignedCost) != "1" {
		t.Errorf("totals = %d tokens, cost %s, unassigned %s", tot.Tokens, pricing.Decimal(tot.Cost), pricing.Decimal(tot.UnassignedCost))
	}
	if !res.Start.Equal(day1) || !res.End.Equal(day1) {
		t.Errorf("window = %v .. %v, want %v", res.Start, res.End, day1)
	}
}

func TestCountFromMetricsIgnoresSpans(t *testing.T) {
	res := run(t, batch(span(1, 0, "chat", 100, 10)), Options{CountFrom: CountMetrics})
	if len(res.Rows) != 0 || res.Counting.SpansNotSelected != 1 || res.Counting.SpansCounted != 0 {
		t.Fatalf("rows = %d, counting = %+v", len(res.Rows), res.Counting)
	}
}

func TestRunRejectsBadOptions(t *testing.T) {
	if _, err := Run(&source.Batch{}, Options{}); err == nil {
		t.Error("missing price table: want error")
	}
	if _, err := Run(&source.Batch{}, Options{Prices: prices(t), CountFrom: "both"}); err == nil {
		t.Error("unknown count-from: want error")
	}
}

func TestTokenOverflowIsAnError(t *testing.T) {
	const huge = int64(1) << 62
	a, b := span(1, 0, "chat", huge, 0), span(2, 0, "chat", huge, 0)
	if _, err := Run(batch(a, b), Options{Prices: prices(t)}); err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatalf("err = %v, want overflow error", err)
	}
}

func TestRowsAreDeterministic(t *testing.T) {
	var spans []source.Span
	for i := byte(1); i <= 40; i++ {
		s := span(i, 0, "chat", int64(i), int64(i))
		s.Resource.ServiceName = string(rune('a' + i%7))
		s.Tokens.CacheRead = int64(i) / 2
		spans = append(spans, s)
	}
	first := run(t, batch(spans...), Options{})
	for n := 0; n < 20; n++ {
		again := run(t, batch(spans...), Options{})
		if len(again.Rows) != len(first.Rows) {
			t.Fatal("row count changed between runs")
		}
		for i := range first.Rows {
			a, b := first.Rows[i], again.Rows[i]
			if a.Service != b.Service || a.TokenType != b.TokenType || a.Tokens != b.Tokens || a.Cost.Cmp(b.Cost) != 0 {
				t.Fatalf("row %d differs between runs: %+v vs %+v", i, a, b)
			}
		}
	}
}
