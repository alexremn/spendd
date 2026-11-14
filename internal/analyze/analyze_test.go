package analyze

import (
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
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
	svcC = source.Resource{ServiceName: "c", K8sNamespace: "ns-c"}
)

func prices(t *testing.T) *pricing.Table {
	t.Helper()
	p, err := pricing.Parse([]byte(testPrices))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// hash16 derives a stable 16-byte identity from parts.
func hash16(parts ...any) [16]byte {
	h := fnv.New128a()
	fmt.Fprint(h, parts...)
	var id [16]byte
	copy(id[:], h.Sum(nil))
	return id
}

// emitter gives each test resource its own instrumentation instance.
func emitter(r source.Resource) [16]byte { return hash16("emitter", r) }

func id(n byte) [8]byte { return [8]byte{n} }

// span builds a usage span of service a in trace 1.
func span(n, parent byte, op string, in, out int64) source.Span {
	return source.Span{
		Link:     source.Link{Trace: [16]byte{1}, Span: id(n), Parent: id(parent)},
		Resource: svcA, Emitter: emitter(svcA), Operation: op, Provider: "openai", ResponseModel: "gpt-test",
		End: day1, Tokens: source.Tokens{Input: in, Output: out},
	}
}

// of moves s to resource r, with r's emitter.
func of(s source.Span, r source.Resource) source.Span {
	s.Resource, s.Emitter = r, emitter(r)
	return s
}

func withResponse(s source.Span, id string) source.Span { s.ResponseID = id; return s }

func inTrace(s source.Span, trace byte) source.Span { s.Trace = [16]byte{trace}; return s }

// hop is a span without usage in trace 1, such as an HTTP or tool span.
func hop(n, parent byte) source.Link {
	return source.Link{Trace: [16]byte{1}, Span: id(n), Parent: id(parent)}
}

func batch(spans ...source.Span) *source.Batch {
	b := &source.Batch{Spans: spans}
	for _, s := range spans {
		b.Links = append(b.Links, s.Link)
	}
	b.Stats.SpansSeen = len(spans)
	return b
}

func withHops(b *source.Batch, hops ...source.Link) *source.Batch {
	b.Links = append(b.Links, hops...)
	b.Stats.SpansSeen += len(hops)
	return b
}

// reversed returns b with its spans and links in the opposite order.
func reversed(b *source.Batch) *source.Batch {
	r := *b
	r.Spans, r.Links = slices.Clone(b.Spans), slices.Clone(b.Links)
	slices.Reverse(r.Spans)
	slices.Reverse(r.Links)
	return &r
}

// tokensByType sums row tokens per token type.
func tokensByType(rows []Row) map[pricing.TokenType]int64 {
	m := map[pricing.TokenType]int64{}
	for _, r := range rows {
		m[r.TokenType] += r.Tokens
	}
	return m
}

// inputByService sums input-type row tokens per service.
func inputByService(rows []Row) map[string]int64 {
	m := map[string]int64{}
	for _, r := range rows {
		if r.TokenType == pricing.Input {
			m[r.Service] += r.Tokens
		}
	}
	return m
}

// rowTokens sums row tokens by "service/signal/token type".
func rowTokens(rows []Row) map[string]int64 {
	m := map[string]int64{}
	for _, r := range rows {
		m[fmt.Sprintf("%s/%s/%s", r.Service, r.Signal, r.TokenType)] += r.Tokens
	}
	return m
}

// hasNumber reports whether s contains n as a whole number.
func hasNumber(s string, n int64) bool {
	return regexp.MustCompile(fmt.Sprintf(`(^|\D)%d(\D|$)`, n)).MatchString(s)
}

// warningWith returns the only warning containing phrase, or fails.
func warningWith(t *testing.T, warnings []string, phrase string) string {
	t.Helper()
	var found []string
	for _, w := range warnings {
		if strings.Contains(w, phrase) {
			found = append(found, w)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one warning containing %q, got %q", phrase, warnings)
	}
	return found[0]
}

func noWarningWith(t *testing.T, warnings []string, phrase string) {
	t.Helper()
	for _, w := range warnings {
		if strings.Contains(w, phrase) {
			t.Errorf("unexpected warning %q", w)
		}
	}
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
	ending := func(s source.Span, d time.Duration) source.Span { s.End = s.End.Add(d); return s }
	provider := func(s source.Span, p string) source.Span { s.Provider = p; return s }
	cycleThroughHop := withHops(batch(span(7, 5, "chat", 100, 10), span(8, 7, "chat", 70, 10)), hop(5, 8))

	tests := []struct {
		name  string
		batch *source.Batch
		want  map[string]int64 // input tokens per service
		count Counting         // compared in full, except SpansSeen
	}{
		{
			name:  "plain leaf spans are all counted",
			batch: batch(span(1, 0, "chat", 100, 10), span(2, 0, "chat", 200, 20)),
			want:  map[string]int64{"a": 300},
			count: Counting{UsageSpans: 2, SpansCounted: 2},
		},
		{
			name:  "re-delivered span is counted once",
			batch: batch(span(1, 0, "chat", 100, 10), span(1, 0, "chat", 100, 10), span(1, 0, "chat", 100, 10)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 1, SpansCounted: 1, DuplicateSpans: 2},
		},
		{
			name:  "same span id in another trace is a different span",
			batch: batch(span(1, 0, "chat", 100, 10), inTrace(span(1, 0, "chat", 100, 10), 2)),
			want:  map[string]int64{"a": 200},
			count: Counting{UsageSpans: 2, SpansCounted: 2},
		},
		{
			name:  "agent parent with cumulative usage is skipped",
			batch: batch(span(1, 0, "invoke_agent", 300, 30), span(2, 1, "chat", 100, 10), span(3, 1, "chat", 200, 20)),
			want:  map[string]int64{"a": 300},
			count: Counting{UsageSpans: 3, SpansCounted: 2, AggregateSpans: 1},
		},
		{
			name:  "fetch_response never counts",
			batch: batch(span(1, 0, "fetch_response", 100, 10)),
			want:  map[string]int64{},
			count: Counting{UsageSpans: 1, AggregateSpans: 1},
		},
		{
			name:  "fetch_response is not an ancestor: a call above it is not its wrapper",
			batch: batch(span(1, 0, "chat", 100, 10), span(2, 1, "fetch_response", 100, 10)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, AggregateSpans: 1},
		},
		{
			name:  "fetch_response is walked through like a span without usage",
			batch: batch(span(1, 0, "chat", 100, 10), span(2, 1, "fetch_response", 100, 10), span(3, 2, "chat", 100, 10)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 3, SpansCounted: 1, AggregateSpans: 1, WrapperSpans: 1},
		},
		{
			name:  "framework span wrapping an SDK span is skipped",
			batch: batch(span(1, 0, "chat", 100, 10), span(2, 1, "chat", 100, 10)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1},
		},
		{
			name:  "wrapper is found through a span without usage in between",
			batch: withHops(batch(span(1, 0, "chat", 100, 10), span(3, 2, "chat", 100, 10)), hop(2, 1)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1},
		},
		{
			name:  "nested wrappers: only the deepest span counts",
			batch: batch(span(1, 0, "", 100, 10), span(2, 1, "", 100, 10), span(3, 2, "chat", 100, 10)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 3, SpansCounted: 1, WrapperSpans: 2},
		},
		{
			name:  "siblings under a span without usage both count",
			batch: withHops(batch(span(2, 1, "chat", 100, 10), span(3, 1, "chat", 200, 20)), hop(1, 0)),
			want:  map[string]int64{"a": 300},
			count: Counting{UsageSpans: 2, SpansCounted: 2},
		},
		{
			name:  "legacy span without operation name counts",
			batch: batch(span(1, 0, "", 100, 10)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 1, SpansCounted: 1},
		},
		{
			name:  "hosted agent without a usage-reporting descendant is counted",
			batch: withHops(batch(span(1, 0, "invoke_agent", 300, 30)), hop(2, 1)),
			want:  map[string]int64{"a": 300},
			count: Counting{UsageSpans: 1, SpansCounted: 1},
		},
		{
			name:  "retrieval over embeddings counts only the embeddings",
			batch: batch(span(1, 0, "retrieval", 100, 0), span(2, 1, "embeddings", 100, 0)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1},
		},
		{
			name: "tool loop counts each turn, not the agent",
			batch: withHops(batch(
				span(1, 0, "invoke_agent", 600, 60), span(2, 1, "chat", 100, 10),
				span(4, 3, "chat", 200, 20), span(6, 5, "chat", 300, 30),
			), hop(3, 1), hop(5, 1)),
			want:  map[string]int64{"a": 600},
			count: Counting{UsageSpans: 4, SpansCounted: 3, AggregateSpans: 1},
		},
		{
			name:  "caller wins over a gateway in another service",
			batch: withHops(batch(span(1, 0, "chat", 100, 10), of(span(3, 2, "chat", 100, 10), svcB)), hop(2, 1)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, DownstreamSpans: 1},
		},
		{
			name:  "agent over another service's calls is counted at the agent",
			batch: batch(span(1, 0, "invoke_agent", 300, 30), of(span(2, 1, "chat", 100, 10), svcB), of(span(3, 1, "chat", 200, 20), svcB)),
			want:  map[string]int64{"a": 300},
			count: Counting{UsageSpans: 3, SpansCounted: 1, DownstreamSpans: 2},
		},
		{
			name:  "everything beneath another service's span is downstream",
			batch: batch(span(1, 0, "chat", 100, 10), of(span(2, 1, "chat", 100, 10), svcB), of(span(3, 2, "chat", 100, 10), svcB)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 3, SpansCounted: 1, DownstreamSpans: 2},
		},
		{
			name:  "A over B over A: only the outer A span counts",
			batch: batch(span(1, 0, "chat", 100, 10), of(span(2, 1, "chat", 70, 10), svcB), span(3, 2, "chat", 50, 10)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 3, SpansCounted: 1, DownstreamSpans: 2},
		},
		{
			name: "same response id reported by two spans keeps the earliest end",
			batch: batch(
				ending(withResponse(span(1, 0, "chat", 100, 10), "r1"), time.Minute),
				withResponse(inTrace(span(2, 0, "chat", 70, 10), 2), "r1"),
			),
			want:  map[string]int64{"a": 70},
			count: Counting{UsageSpans: 2, SpansCounted: 1, DuplicateResponses: 1},
		},
		{
			name:  "response tie on end time goes to the lower trace id",
			batch: batch(withResponse(inTrace(span(1, 0, "chat", 100, 10), 2), "r1"), withResponse(span(2, 0, "chat", 70, 10), "r1")),
			want:  map[string]int64{"a": 70},
			count: Counting{UsageSpans: 2, SpansCounted: 1, DuplicateResponses: 1},
		},
		{
			name:  "response tie within a trace goes to the lower span id",
			batch: batch(withResponse(span(3, 0, "chat", 100, 10), "r1"), withResponse(span(2, 0, "chat", 70, 10), "r1")),
			want:  map[string]int64{"a": 70},
			count: Counting{UsageSpans: 2, SpansCounted: 1, DuplicateResponses: 1},
		},
		{
			name:  "empty response ids never de-duplicate",
			batch: batch(withResponse(span(1, 0, "chat", 100, 10), ""), withResponse(span(2, 0, "chat", 100, 10), "")),
			want:  map[string]int64{"a": 200},
			count: Counting{UsageSpans: 2, SpansCounted: 2},
		},
		{
			name:  "same response id under two providers is two calls",
			batch: batch(withResponse(span(1, 0, "chat", 100, 10), "r1"), provider(withResponse(span(2, 0, "chat", 100, 10), "r1"), "other")),
			want:  map[string]int64{"a": 200},
			count: Counting{UsageSpans: 2, SpansCounted: 2},
		},
		{
			name:  "application retries with distinct responses are all billed",
			batch: batch(withResponse(span(1, 0, "chat", 100, 10), "r1"), withResponse(span(2, 0, "chat", 100, 10), "r2")),
			want:  map[string]int64{"a": 200},
			count: Counting{UsageSpans: 2, SpansCounted: 2},
		},
		{
			name:  "self-parented span is a root",
			batch: batch(span(1, 1, "chat", 100, 10)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 1, SpansCounted: 1},
		},
		{
			name:  "parent cycle is cut at the largest span id",
			batch: batch(span(1, 2, "chat", 100, 10), span(2, 1, "chat", 70, 10)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1},
		},
		{
			name:  "parent cycle is cut at the largest span id whatever the input order",
			batch: batch(span(2, 1, "chat", 70, 10), span(1, 2, "chat", 100, 10)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1},
		},
		{
			name:  "parent cycle through a span without usage",
			batch: cycleThroughHop,
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1},
		},
		{
			name:  "parent cycle through a span without usage, reversed input",
			batch: reversed(cycleThroughHop),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1},
		},
		{
			name:  "cycle across services keeps the span above the cut",
			batch: batch(span(1, 2, "chat", 100, 10), of(span(2, 1, "chat", 70, 10), svcB)),
			want:  map[string]int64{"b": 70},
			count: Counting{UsageSpans: 2, SpansCounted: 1, DownstreamSpans: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{})
			if got := inputByService(res.Rows); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("input by service = %v, want %v", got, tt.want)
			}
			got := res.Counting
			got.SpansSeen = 0
			if got != tt.count {
				t.Errorf("counting = %+v\nwant       %+v", got, tt.count)
			}
		})
	}
}

func TestExcludedSpanCounter(t *testing.T) {
	tests := []struct {
		op        string
		aggregate bool
	}{
		{"invoke_agent", true}, {"invoke_workflow", true}, {"invoke_runner", true}, {"create_agent", true}, {"plan", true},
		{"chat", false}, {"retrieval", false}, {"execute_tool", false}, {"embeddings", false}, {"", false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q over a call", tt.op), func(t *testing.T) {
			c := run(t, batch(span(1, 0, tt.op, 100, 10), span(2, 1, "chat", 100, 10)), Options{}).Counting
			want := Counting{SpansSeen: 2, UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1}
			if tt.aggregate {
				want.WrapperSpans, want.AggregateSpans = 0, 1
			}
			if c != want {
				t.Errorf("counting = %+v\nwant       %+v", c, want)
			}
		})
	}
}

func TestSelectionOwnAndServices(t *testing.T) {
	spanIDs := func(spans []source.Span) []byte {
		var ids []byte
		for _, s := range spans {
			ids = append(ids, s.Span[0])
		}
		slices.Sort(ids)
		return ids
	}
	tests := []struct {
		name     string
		batch    *source.Batch
		counted  []byte
		own      []byte
		services []string
	}{
		{
			name:     "a downstream gateway's own leaf is in its own view",
			batch:    withHops(batch(span(1, 0, "chat", 100, 10), of(span(3, 2, "chat", 100, 10), svcB)), hop(2, 1)),
			counted:  []byte{1},
			own:      []byte{1, 3},
			services: []string{"a", "b"},
		},
		{
			name:     "a wrapper is not in its service's own view",
			batch:    batch(span(1, 0, "chat", 100, 10), span(2, 1, "chat", 100, 10)),
			counted:  []byte{2},
			own:      []byte{2},
			services: []string{"a"},
		},
		{
			name:     "A over B over A: the outer A span has A usage beneath it",
			batch:    batch(span(1, 0, "chat", 100, 10), of(span(2, 1, "chat", 100, 10), svcB), span(3, 2, "chat", 100, 10)),
			counted:  []byte{1},
			own:      []byte{2, 3},
			services: []string{"a", "b"},
		},
		{
			name:     "fetch_response is in no view but marks its service",
			batch:    batch(span(1, 0, "chat", 100, 10), of(span(2, 0, "fetch_response", 100, 10), svcC)),
			counted:  []byte{1},
			own:      []byte{1},
			services: []string{"a", "c"},
		},
		{
			name: "a service whose only span is a duplicate response still reports on spans",
			batch: batch(
				withResponse(span(1, 0, "chat", 100, 10), "r1"),
				of(withResponse(inTrace(span(2, 0, "chat", 100, 10), 2), "r1"), svcB),
			),
			counted:  []byte{1},
			own:      []byte{1, 2},
			services: []string{"a", "b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sel := selectSpans(tt.batch, &Counting{}, newWarnings())
			if got := spanIDs(sel.counted); !slices.Equal(got, tt.counted) {
				t.Errorf("counted = %v, want %v", got, tt.counted)
			}
			if got := spanIDs(sel.own); !slices.Equal(got, tt.own) {
				t.Errorf("own = %v, want %v", got, tt.own)
			}
			var services []string
			for r := range sel.services {
				services = append(services, r.ServiceName)
			}
			slices.Sort(services)
			if !slices.Equal(services, tt.services) {
				t.Errorf("services = %v, want %v", services, tt.services)
			}
		})
	}
}

func TestShortfallWarning(t *testing.T) {
	const phrase = "report more tokens than the calls counted beneath them"
	tests := []struct {
		name  string
		batch *source.Batch
		short int64 // spans falling short; 0 for no warning
		gap   int64 // largest gap
	}{
		{
			name: "agent and wrapper reporting more than the calls beneath them",
			batch: batch(
				span(1, 0, "invoke_agent", 400, 0), span(2, 1, "chat", 100, 0), span(3, 1, "chat", 100, 0),
				inTrace(span(1, 0, "chat", 300, 0), 2), inTrace(span(2, 1, "chat", 250, 0), 2),
			),
			short: 2, gap: 200,
		},
		{
			name:  "agent agreeing with its turns",
			batch: batch(span(1, 0, "invoke_agent", 300, 30), span(2, 1, "chat", 100, 10), span(3, 1, "chat", 200, 20)),
		},
		{
			name:  "difference within 5 percent",
			batch: batch(span(1, 0, "invoke_agent", 310, 0), span(2, 1, "chat", 300, 0)),
		},
		{
			name:  "nested wrappers that agree",
			batch: batch(span(1, 0, "", 100, 10), span(2, 1, "", 100, 10), span(3, 2, "chat", 100, 10)),
		},
		{
			name:  "agent over another service's calls is counted, not checked",
			batch: batch(span(1, 0, "invoke_agent", 400, 0), of(span(2, 1, "chat", 100, 0), svcB)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{})
			if tt.short == 0 {
				noWarningWith(t, res.Warnings, phrase)
				return
			}
			w := warningWith(t, res.Warnings, phrase)
			if !hasNumber(w, tt.short) || !hasNumber(w, tt.gap) {
				t.Errorf("warning %q does not name %d spans and a gap of %d", w, tt.short, tt.gap)
			}
			if c := res.Counting; c.SpansCounted != 3 || c.AggregateSpans != 1 || c.WrapperSpans != 1 {
				t.Errorf("counting changed by the warning: %+v", c)
			}
		})
	}
}

func TestBillableSplit(t *testing.T) {
	tok := func(n byte, t source.Tokens) source.Span { s := span(n, 0, "chat", 0, 0); s.Tokens = t; return s }
	emitted := func(s source.Span, e byte) source.Span { s.Emitter = [16]byte{e}; return s }
	provider := func(s source.Span, p string) source.Span { s.Provider = p; return s }

	tests := []struct {
		name      string
		spans     []source.Span
		want      map[pricing.TokenType]int64
		exclusive int
		reporters string // services named in the exclusive-totals warning; "" for none
	}{
		{
			name:  "inclusive totals are reduced by their subsets",
			spans: []source.Span{tok(1, source.Tokens{Input: 1000, Output: 500, CacheRead: 600, CacheWrite: 100, Reasoning: 200})},
			want: map[pricing.TokenType]int64{
				pricing.Input: 300, pricing.CacheRead: 600, pricing.CacheWrite: 100, pricing.Output: 300, pricing.Reasoning: 200,
			},
		},
		{
			name:  "fully cached input leaves no uncached input row",
			spans: []source.Span{tok(1, source.Tokens{Input: 600, Output: 10, CacheRead: 600})},
			want:  map[pricing.TokenType]int64{pricing.CacheRead: 600, pricing.Output: 10},
		},
		{
			name: "one record proves its emitter reports input without cache reads",
			spans: []source.Span{
				tok(1, source.Tokens{Input: 100, CacheRead: 900}),
				tok(2, source.Tokens{Input: 5000, CacheRead: 200}),
			},
			want:      map[pricing.TokenType]int64{pricing.Input: 5100, pricing.CacheRead: 1100},
			exclusive: 2, reporters: "a",
		},
		{
			name: "the evidence does not carry over to another emitter",
			spans: []source.Span{
				emitted(tok(1, source.Tokens{Input: 100, CacheRead: 900}), 1),
				emitted(tok(2, source.Tokens{Input: 5000, CacheRead: 200}), 2),
			},
			want:      map[pricing.TokenType]int64{pricing.Input: 100 + 4800, pricing.CacheRead: 1100},
			exclusive: 1, reporters: "a",
		},
		{
			name: "the evidence does not carry over to another provider",
			spans: []source.Span{
				tok(1, source.Tokens{Input: 100, CacheRead: 900}),
				provider(tok(2, source.Tokens{Input: 1000, CacheRead: 900}), "other"),
			},
			want:      map[pricing.TokenType]int64{pricing.Input: 100 + 100, pricing.CacheRead: 1800},
			exclusive: 1, reporters: "a",
		},
		{
			name:      "cache reads fit, cache writes do not",
			spans:     []source.Span{tok(1, source.Tokens{Input: 900, CacheRead: 800, CacheWrite: 300})},
			want:      map[pricing.TokenType]int64{pricing.Input: 100, pricing.CacheRead: 800, pricing.CacheWrite: 300},
			exclusive: 1, reporters: "a",
		},
		{
			name:      "cache writes are judged against input once cache reads are known to be excluded",
			spans:     []source.Span{tok(1, source.Tokens{Input: 100, CacheRead: 900, CacheWrite: 50})},
			want:      map[pricing.TokenType]int64{pricing.Input: 50, pricing.CacheRead: 900, pricing.CacheWrite: 50},
			exclusive: 1, reporters: "a",
		},
		{
			name: "output reported without reasoning",
			spans: []source.Span{
				tok(1, source.Tokens{Output: 500, Reasoning: 50}),
				tok(2, source.Tokens{Output: 200, Reasoning: 800}),
			},
			want:      map[pricing.TokenType]int64{pricing.Output: 700, pricing.Reasoning: 850},
			exclusive: 2, reporters: "a",
		},
		{
			name: "every exclusive reporter is named, sorted",
			spans: []source.Span{
				of(tok(1, source.Tokens{Input: 100, CacheRead: 900}), svcB),
				tok(2, source.Tokens{Input: 100, CacheRead: 900}),
			},
			want:      map[pricing.TokenType]int64{pricing.Input: 200, pricing.CacheRead: 1800},
			exclusive: 2, reporters: "a, b",
		},
	}
	const phrase = "totals that exclude cached or reasoning tokens were reported by"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, batch(tt.spans...), Options{})
			if got := tokensByType(res.Rows); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("tokens = %v, want %v", got, tt.want)
			}
			if res.Counting.ExclusiveTotals != tt.exclusive {
				t.Errorf("ExclusiveTotals = %d, want %d", res.Counting.ExclusiveTotals, tt.exclusive)
			}
			if tt.reporters == "" {
				noWarningWith(t, res.Warnings, phrase)
				return
			}
			if w := warningWith(t, res.Warnings, phrase); !strings.Contains(w, phrase+" "+tt.reporters+";") {
				t.Errorf("warning %q does not name exactly %q", w, tt.reporters)
			}
		})
	}
}

func TestExclusiveTotalsWarnOnceAcrossSignals(t *testing.T) {
	s := span(1, 0, "chat", 100, 0)
	s.Tokens.CacheRead = 900
	res := run(t, withPoints(batch(s), metricPoint(svcB, source.KindInput, 100), metricPoint(svcB, source.KindCacheRead, 900)), Options{})
	if res.Counting.ExclusiveTotals != 2 {
		t.Errorf("ExclusiveTotals = %d, want 2", res.Counting.ExclusiveTotals)
	}
	const phrase = "totals that exclude cached or reasoning tokens were reported by"
	if w := warningWith(t, res.Warnings, phrase); !strings.Contains(w, phrase+" a, b;") {
		t.Errorf("warning %q does not name exactly a, b", w)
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

func TestDatedSnapshotPricedAsBaseModel(t *testing.T) {
	const phrase = "is priced as"
	tests := []struct {
		name   string
		model  string
		warned bool
	}{
		{"dated snapshot without its own entry", "gpt-test-20260101", true},
		{"dated snapshot with dashes", "gpt-test-2026-01-01", true},
		{"exact entry", "gpt-test", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := span(1, 0, "chat", 1_000_000, 0)
			s.ResponseModel = tt.model
			res := run(t, batch(s), Options{})
			if len(res.Rows) != 1 || res.Rows[0].PriceRef != "openai/gpt-test" || pricing.Decimal(res.Rows[0].Cost) != "2" {
				t.Fatalf("rows = %+v, want one row priced by openai/gpt-test at 2", res.Rows)
			}
			if !tt.warned {
				noWarningWith(t, res.Warnings, phrase)
				return
			}
			if w := warningWith(t, res.Warnings, phrase); !strings.Contains(w, tt.model) {
				t.Errorf("warning %q does not name %s", w, tt.model)
			}
		})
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
	b := of(span(2, 0, "chat", 500_000, 0), svcB)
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

func TestRunSelectsSignal(t *testing.T) {
	checkout := source.Resource{ServiceName: "checkout"}
	checkoutProd := source.Resource{ServiceName: "checkout", Environment: "prod"}
	checkoutStaging := source.Resource{ServiceName: "checkout", Environment: "staging"}
	checkoutNsProd := source.Resource{ServiceName: "checkout", K8sNamespace: "pay", Environment: "prod"}
	worker := source.Resource{ServiceName: "checkout-worker", Environment: "prod"}
	chat := func(n byte, r source.Resource) source.Span { return of(span(n, 0, "chat", 100, 10), r) }

	tests := []struct {
		name      string
		countFrom CountFrom
		batch     *source.Batch
		want      map[string]int64
		counting  Counting // SpansCounted, SpansNotSelected, PointsCounted and PointsNotSelected only
	}{
		{
			name:      "auto: a service with spans and metrics is counted from spans",
			countFrom: CountAuto,
			batch:     withPoints(batch(chat(1, svcA)), metricPoint(svcA, source.KindInput, 999)),
			want:      map[string]int64{"a/spans/input": 100, "a/spans/output": 10},
			counting:  Counting{SpansCounted: 1, PointsNotSelected: 1},
		},
		{
			name:      "auto: a metrics-only service is counted from metrics",
			countFrom: CountAuto,
			batch:     withPoints(batch(chat(1, svcA)), metricPoint(svcB, source.KindInput, 500)),
			want:      map[string]int64{"a/spans/input": 100, "a/spans/output": 10, "b/metrics/input": 500},
			counting:  Counting{SpansCounted: 1, PointsCounted: 1},
		},
		{
			name:      "metrics: no span is counted, spans not selected are those spans would count",
			countFrom: CountMetrics,
			batch: withPoints(batch(
				span(1, 0, "chat", 100, 10), span(2, 1, "chat", 100, 10),
				withResponse(span(3, 0, "chat", 100, 10), "r1"), withResponse(span(4, 0, "chat", 100, 10), "r1"),
			), metricPoint(svcA, source.KindInput, 999)),
			want:     map[string]int64{"a/metrics/input": 999},
			counting: Counting{SpansNotSelected: 2, PointsCounted: 1},
		},
		{
			name:      "spans: no metric point is counted",
			countFrom: CountSpans,
			batch:     withPoints(batch(chat(1, svcA)), metricPoint(svcB, source.KindInput, 500)),
			want:      map[string]int64{"a/spans/input": 100, "a/spans/output": 10},
			counting:  Counting{SpansCounted: 1, PointsNotSelected: 1},
		},
		{
			name:      "auto: metrics without an environment are covered by spans with one",
			countFrom: CountAuto,
			batch:     withPoints(batch(chat(1, checkoutProd)), metricPoint(checkout, source.KindInput, 500)),
			want:      map[string]int64{"checkout/spans/input": 100, "checkout/spans/output": 10},
			counting:  Counting{SpansCounted: 1, PointsNotSelected: 1},
		},
		{
			name:      "auto: an attribute missing on the span side is no conflict",
			countFrom: CountAuto,
			batch:     withPoints(batch(chat(1, checkoutProd)), metricPoint(checkoutNsProd, source.KindInput, 500)),
			want:      map[string]int64{"checkout/spans/input": 100, "checkout/spans/output": 10},
			counting:  Counting{SpansCounted: 1, PointsNotSelected: 1},
		},
		{
			name:      "auto: metrics of another environment are counted",
			countFrom: CountAuto,
			batch:     withPoints(batch(chat(1, checkoutProd)), metricPoint(checkoutStaging, source.KindInput, 500)),
			want:      map[string]int64{"checkout/spans/input": 100, "checkout/spans/output": 10, "checkout/metrics/input": 500},
			counting:  Counting{SpansCounted: 1, PointsCounted: 1},
		},
		{
			name:      "auto: another service name is never covered",
			countFrom: CountAuto,
			batch:     withPoints(batch(chat(1, checkoutProd)), metricPoint(worker, source.KindInput, 500)),
			want:      map[string]int64{"checkout/spans/input": 100, "checkout/spans/output": 10, "checkout-worker/metrics/input": 500},
			counting:  Counting{SpansCounted: 1, PointsCounted: 1},
		},
		{
			name:      "auto: a gateway whose spans are all downstream keeps its metrics skipped",
			countFrom: CountAuto,
			batch: withPoints(withHops(batch(chat(1, svcA), of(span(3, 2, "chat", 100, 10), svcB)), hop(2, 1)),
				metricPoint(svcB, source.KindInput, 100)),
			want:     map[string]int64{"a/spans/input": 100, "a/spans/output": 10},
			counting: Counting{SpansCounted: 1, PointsNotSelected: 1},
		},
		{
			name:      "auto: an agent service whose agent span was excluded keeps its metrics skipped",
			countFrom: CountAuto,
			batch: withPoints(batch(span(1, 0, "invoke_agent", 300, 30), span(2, 1, "chat", 300, 30)),
				metricPoint(svcA, source.KindInput, 300)),
			want:     map[string]int64{"a/spans/input": 300, "a/spans/output": 30},
			counting: Counting{SpansCounted: 1, PointsNotSelected: 1},
		},
		{
			name:      "auto: a service with only fetch_response spans keeps its metrics skipped",
			countFrom: CountAuto,
			batch:     withPoints(batch(of(span(1, 0, "fetch_response", 100, 10), svcB)), metricPoint(svcB, source.KindInput, 500)),
			want:      map[string]int64{},
			counting:  Counting{PointsNotSelected: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{CountFrom: tt.countFrom})
			if got := rowTokens(res.Rows); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("rows = %v, want %v", got, tt.want)
			}
			c := res.Counting
			sel := Counting{SpansCounted: c.SpansCounted, SpansNotSelected: c.SpansNotSelected, PointsCounted: c.PointsCounted, PointsNotSelected: c.PointsNotSelected}
			if sel != tt.counting {
				t.Errorf("counting = %+v, want %+v", sel, tt.counting)
			}
			if c.PointsSeen != c.PointsCounted+c.PointsNotSelected+c.DuplicatePoints+c.InvalidPoints {
				t.Errorf("points do not add up: %+v", c)
			}
		})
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
	inModel := func(p source.Point, m string) source.Point {
		p.ResponseModel, p.Series = m, hash16(p.Series, m)
		return p
	}
	tests := []struct {
		name  string
		batch *source.Batch
	}{
		{"one bucket", batch(span(1, 0, "chat", huge, 0), span(2, 0, "chat", huge, 0))},
		{
			"all buckets together",
			withPoints(&source.Batch{}, inModel(metricPoint(svcB, source.KindInput, 6e18), "m1"), inModel(metricPoint(svcB, source.KindInput, 6e18), "m2")),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Run(tt.batch, Options{Prices: prices(t)}); err == nil || !strings.Contains(err.Error(), "overflow") {
				t.Fatalf("err = %v, want overflow error", err)
			}
		})
	}
}

func TestRejectedRequestsMakeTheResultIncomplete(t *testing.T) {
	for _, rejected := range []int{0, 3} {
		t.Run(fmt.Sprintf("%d rejected", rejected), func(t *testing.T) {
			b := batch(span(1, 0, "chat", 100, 10))
			b.Stats.RejectedRequests = rejected
			res := run(t, b, Options{})
			if res.Counting.RejectedRequests != rejected {
				t.Errorf("RejectedRequests = %d, want %d", res.Counting.RejectedRequests, rejected)
			}
			var incomplete []string
			for _, w := range res.Warnings {
				if strings.HasPrefix(w, "INCOMPLETE:") {
					incomplete = append(incomplete, w)
				}
			}
			if want := min(rejected, 1); len(incomplete) != want {
				t.Errorf("INCOMPLETE warnings = %q, want %d", incomplete, want)
			}
		})
	}
}

func TestRowsAreDeterministic(t *testing.T) {
	var spans []source.Span
	for i := byte(1); i <= 40; i++ {
		s := of(span(i, 0, "chat", int64(i)*1000, int64(i)), source.Resource{ServiceName: string(rune('a' + i%7))})
		s.Tokens.CacheRead = int64(i) / 2
		if i%5 == 0 {
			s.ResponseModel = "mystery-model" // unpriced: nil cost
		}
		spans = append(spans, s)
	}
	type flatRow struct {
		Row
		cost string
	}
	flatten := func(rows []Row) []flatRow {
		out := make([]flatRow, len(rows))
		for i, r := range rows {
			cost := "unpriced"
			if r.Cost != nil {
				cost = pricing.Decimal(r.Cost)
			}
			r.Cost = nil
			out[i] = flatRow{r, cost}
		}
		return out
	}
	first := run(t, batch(spans...), Options{})
	want := flatten(first.Rows)
	if !slices.ContainsFunc(want, func(r flatRow) bool { return r.cost == "unpriced" }) {
		t.Fatal("no unpriced row: the nil cost path is not exercised")
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for n := 0; n < 20; n++ {
		shuffled := slices.Clone(spans)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		again := run(t, batch(shuffled...), Options{})
		if got := flatten(again.Rows); !reflect.DeepEqual(got, want) {
			t.Fatalf("rows differ between runs:\n%+v\n%+v", got, want)
		}
		if !slices.Equal(again.Warnings, first.Warnings) {
			t.Fatalf("warnings differ between runs:\n%q\n%q", again.Warnings, first.Warnings)
		}
	}
}

func TestSpanWarningsAreSilentWhenMetricsAreForced(t *testing.T) {
	const shortfall = "report more tokens than the calls counted beneath them"
	agentOverOneTurn := func() *source.Batch {
		return batch(span(1, 0, "invoke_agent", 5000, 500), span(2, 1, "chat", 1000, 100))
	}
	warningWith(t, run(t, agentOverOneTurn(), Options{}).Warnings, shortfall)
	// With metrics forced the spans are not used, so what is odd about them is noise.
	noWarningWith(t, run(t, agentOverOneTurn(), Options{CountFrom: CountMetrics}).Warnings, shortfall)
}
