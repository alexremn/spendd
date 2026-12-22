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
  - {provider: openai, model: gpt-test, effective_from: 2026-06-01, input: 4, output: 20, cache_read: 1, cache_write: 5, cache_write_1h: 8, reasoning: 30}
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
func withCacheRead(s source.Span, n int64) source.Span  { s.Tokens.CacheRead = n; return s }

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
			name:  "execute_tool with usage and nothing beneath it is counted",
			batch: batch(span(1, 0, "invoke_agent", 300, 30), span(2, 1, "execute_tool", 300, 30)),
			want:  map[string]int64{"a": 300},
			count: Counting{UsageSpans: 2, SpansCounted: 1, AggregateSpans: 1},
		},
		{
			name: "downstream spans are counted before response de-duplication",
			batch: batch(
				span(1, 0, "chat", 100, 10), of(withResponse(span(2, 1, "chat", 100, 10), "R"), svcB),
				inTrace(span(1, 0, "chat", 100, 10), 2), of(withResponse(inTrace(span(2, 1, "chat", 100, 10), 2), "R"), svcB),
			),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 4, SpansCounted: 1, WrapperSpans: 2, DownstreamSpans: 2, DuplicateResponses: 1},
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
			name:  "a gateway's span in another service is counted for the caller",
			batch: withHops(batch(span(1, 0, "chat", 70, 10), of(span(3, 2, "chat", 100, 10), svcB)), hop(2, 1)),
			want:  map[string]int64{"a": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1, DownstreamSpans: 1},
		},
		{
			name:  "agent over another service's calls: the calls are counted for the agent's service",
			batch: batch(span(1, 0, "invoke_agent", 300, 30), of(span(2, 1, "chat", 100, 10), svcB), of(span(3, 1, "chat", 200, 20), svcB)),
			want:  map[string]int64{"a": 300},
			count: Counting{UsageSpans: 3, SpansCounted: 2, AggregateSpans: 1, DownstreamSpans: 2},
		},
		{
			name:  "the innermost of several spans of another service is counted for the caller",
			batch: batch(span(1, 0, "chat", 100, 10), of(span(2, 1, "chat", 100, 10), svcB), of(span(3, 2, "chat", 90, 10), svcB)),
			want:  map[string]int64{"a": 90},
			count: Counting{UsageSpans: 3, SpansCounted: 1, WrapperSpans: 2, DownstreamSpans: 1},
		},
		{
			name:  "A over B over A: the inner A span is counted, not downstream",
			batch: batch(span(1, 0, "chat", 100, 10), of(span(2, 1, "chat", 70, 10), svcB), span(3, 2, "chat", 50, 10)),
			want:  map[string]int64{"a": 50},
			count: Counting{UsageSpans: 3, SpansCounted: 1, WrapperSpans: 2},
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
			name:  "cycle across services: the span below the cut is counted for the span above it",
			batch: batch(span(1, 2, "chat", 100, 10), of(span(2, 1, "chat", 70, 10), svcB)),
			want:  map[string]int64{"b": 100},
			count: Counting{UsageSpans: 2, SpansCounted: 1, WrapperSpans: 1, DownstreamSpans: 1},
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
		name       string
		batch      *source.Batch
		counted    []byte
		attributed []string // service of each counted call, in span ID order
		own        []byte
		usage      []byte
		services   []string
	}{
		{
			name:       "a gateway's leaf is counted for the caller and is in the gateway's own view",
			batch:      withHops(batch(span(1, 0, "chat", 100, 10), of(span(3, 2, "chat", 100, 10), svcB)), hop(2, 1)),
			counted:    []byte{3},
			attributed: []string{"a"},
			own:        []byte{1, 3},
			usage:      []byte{1, 3},
			services:   []string{"a", "b"},
		},
		{
			name:       "a wrapper is not in its service's own view",
			batch:      batch(span(1, 0, "chat", 100, 10), span(2, 1, "chat", 100, 10)),
			counted:    []byte{2},
			attributed: []string{"a"},
			own:        []byte{2},
			usage:      []byte{1, 2},
			services:   []string{"a"},
		},
		{
			name:       "A over B over A: the outer A span has A usage beneath it",
			batch:      batch(span(1, 0, "chat", 100, 10), of(span(2, 1, "chat", 100, 10), svcB), span(3, 2, "chat", 100, 10)),
			counted:    []byte{3},
			attributed: []string{"a"},
			own:        []byte{2, 3},
			usage:      []byte{1, 2, 3},
			services:   []string{"a", "b"},
		},
		{
			name:       "fetch_response is in no view and does not mark its service",
			batch:      batch(span(1, 0, "chat", 100, 10), of(span(2, 0, "fetch_response", 100, 10), svcC)),
			counted:    []byte{1},
			attributed: []string{"a"},
			own:        []byte{1},
			usage:      []byte{1},
			services:   []string{"a"},
		},
		{
			name: "a service whose only span is a duplicate response still reports on spans",
			batch: batch(
				withResponse(span(1, 0, "chat", 100, 10), "r1"),
				of(withResponse(inTrace(span(2, 0, "chat", 100, 10), 2), "r1"), svcB),
			),
			counted:    []byte{1},
			attributed: []string{"a"},
			own:        []byte{1, 2},
			usage:      []byte{1, 2},
			services:   []string{"a", "b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sel := selectSpans(tt.batch, &Counting{}, newWarnings())
			calls := slices.Clone(sel.counted)
			slices.SortFunc(calls, func(a, b call) int { return int(a.span.Span[0]) - int(b.span.Span[0]) })
			var counted []byte
			var attributed []string
			for _, k := range calls {
				counted = append(counted, k.span.Span[0])
				attributed = append(attributed, k.res.ServiceName)
			}
			if !slices.Equal(counted, tt.counted) || !slices.Equal(attributed, tt.attributed) {
				t.Errorf("counted = %v for %v, want %v for %v", counted, attributed, tt.counted, tt.attributed)
			}
			if got := spanIDs(sel.own); !slices.Equal(got, tt.own) {
				t.Errorf("own = %v, want %v", got, tt.own)
			}
			if got := spanIDs(sel.usage); !slices.Equal(got, tt.usage) {
				t.Errorf("usage = %v, want %v", got, tt.usage)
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
		name     string
		batch    *source.Batch
		short    int64    // spans falling short; 0 for no warning
		gap      int64    // largest gap
		counting Counting // when warned: SpansCounted, AggregateSpans and WrapperSpans
	}{
		{
			name: "agent and wrapper reporting more than the calls beneath them",
			batch: batch(
				span(1, 0, "invoke_agent", 400, 0), span(2, 1, "chat", 100, 0), span(3, 1, "chat", 100, 0),
				inTrace(span(1, 0, "chat", 300, 0), 2), inTrace(span(2, 1, "chat", 250, 0), 2),
			),
			short: 2, gap: 200,
			counting: Counting{SpansCounted: 3, AggregateSpans: 1, WrapperSpans: 1},
		},
		{
			name:  "agent over another service's call that reports less",
			batch: batch(span(1, 0, "invoke_agent", 400, 0), of(span(2, 1, "chat", 100, 0), svcB)),
			short: 1, gap: 300,
			counting: Counting{SpansCounted: 1, AggregateSpans: 1},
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
			name:  "agent over another service's calls that agree",
			batch: batch(span(1, 0, "invoke_agent", 400, 0), of(span(2, 1, "chat", 400, 0), svcB)),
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
			c := res.Counting
			if got := (Counting{SpansCounted: c.SpansCounted, AggregateSpans: c.AggregateSpans, WrapperSpans: c.WrapperSpans}); got != tt.counting {
				t.Errorf("counting = %+v, want %+v", got, tt.counting)
			}
		})
	}
}

// rowsBy sums row tokens by "service/provider/model/token type".
func rowsBy(rows []Row) map[string]int64 {
	m := map[string]int64{}
	for _, r := range rows {
		m[fmt.Sprintf("%s/%s/%s/%s", r.Service, r.Provider, r.Model, r.TokenType)] += r.Tokens
	}
	return m
}

func TestOutermostServiceGetsTheInnermostRecord(t *testing.T) {
	const shortfall = "report more tokens than the calls counted beneath them"
	call := func(n, parent byte, op string, r source.Resource, provider, model string, in, out int64) source.Span {
		s := of(span(n, parent, op, in, out), r)
		s.Provider, s.ResponseModel = provider, model
		return s
	}
	gatewayFor := func(callerIn int64) *source.Batch {
		return withHops(batch(
			call(1, 0, "chat", svcA, "openai", "alias", callerIn, 100),
			withResponse(call(3, 2, "chat", svcB, "anthropic", "real", 1000, 100), "R"),
		), hop(2, 1))
	}
	tests := []struct {
		name     string
		batch    *source.Batch
		want     map[string]int64
		counting Counting // SpansCounted, AggregateSpans, WrapperSpans and DownstreamSpans
		short    bool     // the shortfall warning is expected
	}{
		{
			name:     "a gateway's record is counted for the calling app",
			batch:    gatewayFor(1000),
			want:     map[string]int64{"a/anthropic/real/input": 1000, "a/anthropic/real/output": 100},
			counting: Counting{SpansCounted: 1, WrapperSpans: 1, DownstreamSpans: 1},
		},
		{
			name:     "a caller reporting only output gets the gateway's full record",
			batch:    gatewayFor(0),
			want:     map[string]int64{"a/anthropic/real/input": 1000, "a/anthropic/real/output": 100},
			counting: Counting{SpansCounted: 1, WrapperSpans: 1, DownstreamSpans: 1},
		},
		{
			// LiteLLM sends gen_ai.system as "", so its record names no provider.
			name: "a gateway's record without a provider takes the caller's",
			batch: withHops(batch(
				call(1, 0, "chat", svcA, "anthropic", "real", 1000, 100),
				withResponse(call(3, 2, "chat", svcB, "", "real", 1000, 100), "R"),
			), hop(2, 1)),
			want:     map[string]int64{"a/anthropic/real/input": 1000, "a/anthropic/real/output": 100},
			counting: Counting{SpansCounted: 1, WrapperSpans: 1, DownstreamSpans: 1},
		},
		{
			// The gateway's input excludes its cache reads, which only its own record shows:
			// the evidence must be read under the provider the record is priced with.
			name: "a gateway's record without a provider keeps its own cache convention",
			batch: withHops(batch(
				call(1, 0, "chat", svcA, "anthropic", "real", 0, 100),
				withCacheRead(withResponse(call(3, 2, "chat", svcB, "", "real", 239, 100), "R"), 1200),
			), hop(2, 1)),
			want:     map[string]int64{"a/anthropic/real/input": 239, "a/anthropic/real/cache_read": 1200, "a/anthropic/real/output": 100},
			counting: Counting{SpansCounted: 1, WrapperSpans: 1, DownstreamSpans: 1},
		},
		{
			name: "an agent's own call and its gateway call are both counted for the agent",
			batch: withHops(batch(
				call(1, 0, "invoke_agent", svcA, "openai", "gpt-test", 2000, 200),
				call(2, 1, "chat", svcA, "openai", "gpt-test", 1000, 100),
				call(4, 3, "chat", svcB, "anthropic", "real", 1000, 100),
			), hop(3, 1)),
			want: map[string]int64{
				"a/openai/gpt-test/input": 1000, "a/openai/gpt-test/output": 100,
				"a/anthropic/real/input": 1000, "a/anthropic/real/output": 100,
			},
			counting: Counting{SpansCounted: 2, AggregateSpans: 1, DownstreamSpans: 1},
		},
		{
			name: "A over B over A: the inner A call is counted, not downstream",
			batch: batch(
				call(1, 0, "chat", svcA, "openai", "gpt-test", 50, 5),
				call(2, 1, "chat", svcB, "anthropic", "real", 50, 5),
				call(3, 2, "chat", svcA, "openai", "gpt-test", 50, 5),
			),
			want:     map[string]int64{"a/openai/gpt-test/input": 50, "a/openai/gpt-test/output": 5},
			counting: Counting{SpansCounted: 1, WrapperSpans: 2},
		},
		{
			name: "a relay through two services is counted for the first with the last one's record",
			batch: batch(
				call(1, 0, "chat", svcA, "openai", "alias", 1000, 100),
				call(2, 1, "chat", svcB, "anthropic", "relay", 1000, 100),
				call(3, 2, "chat", svcC, "c-prov", "c-model", 1000, 100),
			),
			want:     map[string]int64{"a/c-prov/c-model/input": 1000, "a/c-prov/c-model/output": 100},
			counting: Counting{SpansCounted: 1, WrapperSpans: 2, DownstreamSpans: 1},
		},
		{
			name: "one gateway called by two apps in one trace",
			batch: withHops(batch(
				call(2, 1, "chat", svcA, "openai", "alias", 500, 50),
				call(3, 2, "chat", svcB, "anthropic", "real", 1000, 100),
				call(4, 1, "chat", svcC, "openai", "alias", 400, 40),
				call(5, 4, "chat", svcB, "anthropic", "real", 700, 70),
			), hop(1, 0)),
			want: map[string]int64{
				"a/anthropic/real/input": 1000, "a/anthropic/real/output": 100,
				"c/anthropic/real/input": 700, "c/anthropic/real/output": 70,
			},
			counting: Counting{SpansCounted: 2, WrapperSpans: 2, DownstreamSpans: 2},
		},
		{
			name: "a hosted agent over another service's call: only that call, and the gap is told",
			batch: batch(
				call(1, 0, "invoke_agent", svcA, "openai", "gpt-test", 1000, 100),
				call(2, 1, "chat", svcB, "openai", "m2", 500, 50),
			),
			want:     map[string]int64{"a/openai/m2/input": 500, "a/openai/m2/output": 50},
			counting: Counting{SpansCounted: 1, AggregateSpans: 1, DownstreamSpans: 1},
			short:    true,
		},
		{
			name:     "an uninstrumented caller leaves the call with the gateway",
			batch:    withHops(batch(call(2, 1, "chat", svcB, "anthropic", "real", 1000, 100)), hop(1, 0)),
			want:     map[string]int64{"b/anthropic/real/input": 1000, "b/anthropic/real/output": 100},
			counting: Counting{SpansCounted: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{})
			if got := rowsBy(res.Rows); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("rows = %v\nwant   %v", got, tt.want)
			}
			c := res.Counting
			got := Counting{SpansCounted: c.SpansCounted, AggregateSpans: c.AggregateSpans, WrapperSpans: c.WrapperSpans, DownstreamSpans: c.DownstreamSpans}
			if got != tt.counting {
				t.Errorf("counting = %+v, want %+v", got, tt.counting)
			}
			if tt.short {
				warningWith(t, res.Warnings, shortfall)
			} else {
				noWarningWith(t, res.Warnings, shortfall)
			}
		})
	}
}

// A gateway such as LiteLLM reports input with the cached tokens in it and does not say how
// many were cached; the caller's span of the same call does.
func TestGatewayRecordTakesTheCallersCacheSplit(t *testing.T) {
	cached := func(s source.Span, read, write, write1h int64) source.Span {
		s.Tokens.CacheRead, s.Tokens.CacheWrite, s.Tokens.CacheWrite1h = read, write, write1h
		return s
	}
	gateway := func(n, parent byte, in int64) source.Span {
		s := withResponse(of(span(n, parent, "chat", in, 100), svcB), "R")
		s.End = s.End.Add(-time.Millisecond) // it answers before its caller is done
		return s
	}
	noProvider := func(s source.Span) source.Span { s.Provider = ""; return s }
	split := func(in, read, write, write1h int64) map[pricing.TokenType]int64 {
		m := map[pricing.TokenType]int64{pricing.Output: 100}
		for typ, n := range map[pricing.TokenType]int64{pricing.Input: in, pricing.CacheRead: read, pricing.CacheWrite: write, pricing.CacheWrite1h: write1h} {
			if n > 0 {
				m[typ] = n
			}
		}
		return m
	}
	tests := []struct {
		name  string
		batch *source.Batch
		want  map[pricing.TokenType]int64
	}{
		{
			name:  "caller input includes the cached tokens",
			batch: batch(cached(span(1, 0, "chat", 1000, 100), 700, 200, 150), gateway(2, 1, 1000)),
			want:  split(100, 700, 50, 150),
		},
		{
			name:  "caller input leaves the cached tokens out",
			batch: batch(cached(span(1, 0, "chat", 100, 100), 700, 200, 0), gateway(2, 1, 1000)),
			want:  split(100, 700, 200, 0),
		},
		{
			name: "through a framework span that does not report them either",
			batch: batch(cached(span(1, 0, "chat", 1000, 100), 700, 200, 0), span(2, 1, "chat", 1000, 100),
				gateway(3, 2, 1000)),
			want: split(100, 700, 200, 0),
		},
		{
			name:  "an agent's sum is not the call's",
			batch: batch(cached(span(1, 0, "invoke_agent", 1000, 100), 700, 200, 0), gateway(2, 1, 1000)),
			want:  split(1000, 0, 0, 0),
		},
		{
			name:  "a caller whose input is another number describes something else",
			batch: batch(cached(span(1, 0, "chat", 3000, 300), 700, 200, 0), gateway(2, 1, 1000)),
			want:  split(1000, 0, 0, 0),
		},
		{
			name:  "the gateway's own cache counts are kept",
			batch: batch(cached(span(1, 0, "chat", 1000, 100), 700, 200, 0), cached(gateway(2, 1, 1000), 600, 100, 0)),
			want:  split(300, 600, 100, 0),
		},
		{
			name:  "only the 1-hour part is missing",
			batch: batch(cached(span(1, 0, "chat", 1000, 100), 700, 200, 150), cached(gateway(2, 1, 1000), 700, 200, 0)),
			want:  split(100, 700, 50, 150),
		},
		{
			name:  "only the 1-hour part is missing and the caller leaves cached tokens out",
			batch: batch(cached(span(1, 0, "chat", 100, 100), 700, 200, 150), cached(gateway(2, 1, 1000), 700, 200, 0)),
			want:  split(100, 700, 50, 150),
		},
		{
			name:  "only the 1-hour part is missing and the gateway leaves cached tokens out",
			batch: batch(cached(span(1, 0, "chat", 1000, 100), 700, 200, 150), cached(gateway(2, 1, 100), 700, 200, 0)),
			want:  split(100, 700, 50, 150),
		},
		{
			name:  "caller input leaves out cached tokens that would fit in it",
			batch: batch(cached(span(1, 0, "chat", 1000, 100), 700, 0, 0), gateway(2, 1, 1700)),
			want:  split(1000, 700, 0, 0),
		},
		{
			name:  "the 1-hour part of another number of tokens is not taken",
			batch: batch(cached(span(1, 0, "chat", 5000, 100), 0, 200, 200), cached(gateway(2, 1, 1000), 0, 200, 0)),
			want:  split(800, 0, 200, 0),
		},
		{
			name:  "trace context was lost and the gateway names no provider",
			batch: batch(withResponse(cached(span(1, 0, "chat", 1000, 100), 700, 200, 0), "R"), inTrace(noProvider(gateway(2, 0, 1000)), 2)),
			want:  split(100, 700, 200, 0),
		},
		{
			name:  "trace context was lost between the two",
			batch: batch(withResponse(cached(span(1, 0, "chat", 1000, 100), 700, 200, 0), "R"), inTrace(gateway(2, 0, 1000), 2)),
			want:  split(100, 700, 200, 0),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for order, b := range map[string]*source.Batch{"in order": tt.batch, "reversed": reversed(tt.batch)} {
				if got := tokensByType(run(t, b, Options{}).Rows); !reflect.DeepEqual(got, tt.want) {
					t.Errorf("%s: tokens = %v, want %v", order, got, tt.want)
				}
			}
		})
	}
}

func TestCachedTokensTheCountedCallsLackAreWarnedAbout(t *testing.T) {
	const phrase = "more cached tokens than the calls counted beneath them"
	read := func(s source.Span, n int64) source.Span { return withCacheRead(s, n) }
	gateway := func(n, parent byte, in int64) source.Span { return of(span(n, parent, "chat", in, 100), svcB) }
	exclusive := inTrace(read(gateway(9, 0, 100), 900), 9) // shows that the gateway leaves cached tokens out
	tests := []struct {
		name  string
		batch *source.Batch
		read  int64 // cache reads counted
		gap   int64 // 0: no warning
	}{
		{"two calls under one caller: which one hit the cache is not known",
			batch(read(span(1, 0, "chat", 1000, 200), 700), gateway(2, 1, 1000), gateway(3, 1, 1000)), 0, 700},
		{"one of two calls reports them",
			batch(read(span(1, 0, "chat", 2000, 200), 700), read(gateway(2, 1, 1000), 700), gateway(3, 1, 1000)), 700, 0},
		{"an agent's sum over a call without them",
			batch(read(span(1, 0, "invoke_agent", 1000, 100), 700), gateway(2, 1, 1000)), 0, 700},
		{"the gateway is known to leave cached tokens out of its input",
			batch(read(span(1, 0, "chat", 1000, 100), 700), gateway(2, 1, 1000), exclusive), 900, 700},
		{"taken from the caller", batch(read(span(1, 0, "chat", 1000, 100), 700), gateway(2, 1, 1000)), 700, 0},
		{"a missing call is the other warning",
			batch(read(span(1, 0, "invoke_agent", 5000, 500), 700), gateway(2, 1, 1000)), 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for order, b := range map[string]*source.Batch{"in order": tt.batch, "reversed": reversed(tt.batch)} {
				res := run(t, b, Options{})
				if got := tokensByType(res.Rows)[pricing.CacheRead]; got != tt.read {
					t.Errorf("%s: cache reads = %d, want %d", order, got, tt.read)
				}
				if tt.gap == 0 {
					noWarningWith(t, res.Warnings, phrase)
				} else if w := warningWith(t, res.Warnings, phrase); !hasNumber(w, tt.gap) {
					t.Errorf("%s: warning %q does not name %d", order, w, tt.gap)
				}
			}
		})
	}
}

func TestResponseDedupAcrossTraces(t *testing.T) {
	at := func(h, m, s int) time.Time { return time.Date(2026, 3, 1, h, m, s, 0, time.UTC) }
	timed := func(s source.Span, start, end time.Time) source.Span { s.Start, s.End = start, end; return s }
	// gateway is B's span for response R; app is A's span reporting the same response.
	gateway := func(n, parent, trace byte, start, end time.Time) source.Span {
		s := of(withResponse(inTrace(span(n, parent, "chat", 1000, 100), trace), "R"), svcB)
		s.Provider, s.ResponseModel = "anthropic", "real"
		return timed(s, start, end)
	}
	app := func(n, trace byte, start, end time.Time) source.Span {
		s := of(withResponse(inTrace(span(n, 0, "chat", 999, 99), trace), "R"), svcA)
		s.Provider, s.ResponseModel = "anthropic", "alias"
		return timed(s, start, end)
	}
	forA := map[string]int64{"a/anthropic/real/input": 1000, "a/anthropic/real/output": 100}
	forB := map[string]int64{"b/anthropic/real/input": 1000, "b/anthropic/real/output": 100}
	tests := []struct {
		name  string
		batch *source.Batch
		want  map[string]int64
	}{
		{
			name: "a gateway reached through an app and directly is one call",
			batch: batch(
				of(span(1, 0, "chat", 1000, 100), svcA),
				gateway(2, 1, 1, time.Time{}, at(10, 0, 2)),
				gateway(3, 0, 2, time.Time{}, at(10, 0, 5)),
			),
			want: forA,
		},
		{
			name:  "an app span in another trace that encloses the gateway's takes the call",
			batch: batch(gateway(1, 0, 1, at(10, 0, 1), at(10, 0, 2)), app(1, 2, at(10, 0, 0), at(10, 0, 3))),
			want:  forA,
		},
		{
			name:  "an app span starting at the same instant encloses it too",
			batch: batch(gateway(1, 0, 1, at(10, 0, 1), at(10, 0, 2)), app(1, 2, at(10, 0, 1), at(10, 0, 3))),
			want:  forA,
		},
		{
			name:  "a span of another service that starts later does not take the call",
			batch: batch(gateway(1, 0, 1, at(10, 0, 1), at(10, 0, 2)), app(1, 2, at(10, 0, 1).Add(48*time.Hour), at(10, 0, 3).Add(48*time.Hour))),
			want:  forB,
		},
		{
			name:  "no start on the kept span keeps the attribution",
			batch: batch(gateway(1, 0, 1, time.Time{}, at(10, 0, 2)), app(1, 2, at(10, 0, 0), at(10, 0, 3))),
			want:  forB,
		},
		{
			name:  "no start on the duplicate keeps the attribution",
			batch: batch(gateway(1, 0, 1, at(10, 0, 1), at(10, 0, 2)), app(1, 2, time.Time{}, at(10, 0, 3))),
			want:  forB,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{})
			if got := rowsBy(res.Rows); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("rows = %v\nwant   %v", got, tt.want)
			}
			if c := res.Counting; c.SpansCounted != 1 || c.DuplicateResponses != 1 {
				t.Errorf("counting = %+v, want one call and one duplicate response", c)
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
			name:  "1-hour cache writes are split from the other cache writes",
			spans: []source.Span{tok(1, source.Tokens{Input: 1000, Output: 10, CacheWrite: 600, CacheWrite1h: 400})},
			want: map[pricing.TokenType]int64{
				pricing.Input: 400, pricing.CacheWrite: 200, pricing.CacheWrite1h: 400, pricing.Output: 10,
			},
		},
		{
			name:  "1-hour cache writes never exceed the cache writes they are part of",
			spans: []source.Span{tok(1, source.Tokens{Input: 1000, CacheWrite: 100, CacheWrite1h: 500})},
			want:  map[pricing.TokenType]int64{pricing.Input: 900, pricing.CacheWrite1h: 100},
		},
		{
			name:      "cache reads fit, cache writes do not",
			spans:     []source.Span{tok(1, source.Tokens{Input: 900, CacheRead: 800, CacheWrite: 300})},
			want:      map[pricing.TokenType]int64{pricing.Input: 100, pricing.CacheRead: 800, pricing.CacheWrite: 300},
			exclusive: 1, reporters: "a",
		},
		{
			name:      "an emitter proven to exclude cache reads also excludes cache writes",
			spans:     []source.Span{tok(1, source.Tokens{Input: 100, CacheRead: 900, CacheWrite: 50})},
			want:      map[pricing.TokenType]int64{pricing.Input: 100, pricing.CacheRead: 900, pricing.CacheWrite: 50},
			exclusive: 1, reporters: "a",
		},
		{
			name: "cache-read evidence on one record excludes cache writes on another",
			spans: []source.Span{
				tok(1, source.Tokens{Input: 100, CacheRead: 900}),
				tok(2, source.Tokens{Input: 5000, CacheWrite: 2000}),
			},
			want:      map[pricing.TokenType]int64{pricing.Input: 5100, pricing.CacheRead: 900, pricing.CacheWrite: 2000},
			exclusive: 2, reporters: "a",
		},
		{
			name: "a span that is not counted is still evidence for its emitter",
			spans: []source.Span{
				emitted(tok(1, source.Tokens{Input: 100, CacheRead: 900}), 1),
				emitted(func() source.Span { s := tok(2, source.Tokens{Input: 100}); s.Parent = id(1); return s }(), 2),
				emitted(tok(3, source.Tokens{Input: 5000, CacheRead: 300}), 1),
			},
			want:      map[pricing.TokenType]int64{pricing.Input: 100 + 5000, pricing.CacheRead: 300},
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

func TestOneHourCacheWritesHaveTheirOwnRate(t *testing.T) {
	late := span(1, 0, "chat", 2_000_000, 0)
	late.End = day2
	late.Tokens.CacheWrite, late.Tokens.CacheWrite1h = 2_000_000, 1_000_000
	early := span(2, 0, "chat", 1_000_000, 0) // the early entry has no cache_write_1h rate
	early.Tokens.CacheWrite, early.Tokens.CacheWrite1h = 1_000_000, 1_000_000

	res := run(t, batch(late, early), Options{})
	got := map[string]string{}
	for _, r := range res.Rows {
		cost := "unpriced"
		if r.Cost != nil {
			cost = pricing.Decimal(r.Cost)
		}
		got[r.Day+" "+string(r.TokenType)] = cost
	}
	want := map[string]string{
		"2026-03-01 cache_write_1h": "unpriced",
		"2026-07-01 cache_write":    "5",
		"2026-07-01 cache_write_1h": "8",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("costs = %v, want %v", got, want)
	}
	warningWith(t, res.Warnings, "UNPRICED openai/gpt-test: 1000000 tokens have no cost (no cache_write_1h rate")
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

func loadTeams(t *testing.T, doc string) *attribution.Rules {
	t.Helper()
	teams, err := attribution.Load(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	return teams
}

// A default names the team of what no rule matched; it does not make that cost assigned,
// and a rule that happens to name the same owner does not make its cost unassigned.
func TestTeamsDefaultIsStillUnassigned(t *testing.T) {
	teams := loadTeams(t, "version: 1\ndefault: shared\nrules:\n  - owner: shared\n    match:\n      k8s.namespace.name: [ns-a]\n")
	a := span(1, 0, "chat", 1_000_000, 0)
	b := of(span(2, 0, "chat", 500_000, 0), svcB)
	res := run(t, batch(a, b), Options{Teams: teams})

	for _, row := range res.Rows {
		if row.Team != "shared" || row.Unassigned != (row.Service == "b") {
			t.Errorf("service %s: team %q, unassigned %v; want shared, and only b unassigned", row.Service, row.Team, row.Unassigned)
		}
	}
	if tot := res.Totals(); pricing.Decimal(tot.Cost) != "3" || pricing.Decimal(tot.UnassignedCost) != "1" {
		t.Errorf("cost %s, unassigned %s; want 3 and 1", pricing.Decimal(tot.Cost), pricing.Decimal(tot.UnassignedCost))
	}
}

func TestTeamsWarnAboutKeysSpenddDoesNotRead(t *testing.T) {
	const phrase = "teams file: rules match on"
	teams := loadTeams(t, "version: 1\nrules:\n  - owner: x\n    match:\n      namespace: [ns-a]\n  - owner: y\n    match:\n      service.name: [a]\n")
	res := run(t, batch(span(1, 0, "chat", 10, 0)), Options{Teams: teams})

	if w := warningWith(t, res.Warnings, phrase); !strings.Contains(w, `"namespace"`) || strings.Contains(w, `"service.name"`) {
		t.Errorf("warning = %q, want it to name only namespace", w)
	}
	if res.Rows[0].Team != "y" {
		t.Errorf("team = %q, want y: the rule on an unread key never matches", res.Rows[0].Team)
	}

	known := loadTeams(t, "version: 1\nrules:\n  - owner: y\n    match:\n      service.name: [a]\n      service.namespace: [a]\n      k8s.namespace.name: [a]\n      deployment.environment.name: [a]\n")
	noWarningWith(t, run(t, batch(span(1, 0, "chat", 10, 0)), Options{Teams: known}).Warnings, phrase)
	noWarningWith(t, run(t, batch(span(1, 0, "chat", 10, 0)), Options{}).Warnings, phrase)
}

func TestTeamsAndTotals(t *testing.T) {
	teams := loadTeams(t, "version: 1\nrules:\n  - owner: alpha\n    match:\n      k8s.namespace.name: [ns-a]\n")
	a := span(1, 0, "chat", 1_000_000, 0)
	b := of(span(2, 0, "chat", 500_000, 0), svcB)
	res := run(t, batch(a, b), Options{Teams: teams})

	if res.Rows[0].Team != attribution.Unassigned || res.Rows[1].Team != "alpha" {
		t.Fatalf("teams = %q, %q; want unassigned first, then alpha", res.Rows[0].Team, res.Rows[1].Team)
	}
	if !res.Rows[0].Unassigned || res.Rows[1].Unassigned {
		t.Errorf("unassigned = %v, %v; want true, false", res.Rows[0].Unassigned, res.Rows[1].Unassigned)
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
			name:      "auto: a service with only fetch_response spans is counted from metrics",
			countFrom: CountAuto,
			batch:     withPoints(batch(of(span(1, 0, "fetch_response", 100, 10), svcB)), metricPoint(svcB, source.KindInput, 500)),
			want:      map[string]int64{"b/metrics/input": 500},
			counting:  Counting{PointsCounted: 1},
		},
		{
			name:      "auto: a worker with a chat span without usage and a fetch_response with usage is counted from metrics",
			countFrom: CountAuto,
			batch: withPoints(withHops(batch(of(span(2, 1, "fetch_response", 1000, 100), worker)), hop(1, 0)),
				metricPoint(worker, source.KindInput, 1000), metricPoint(worker, source.KindOutput, 100)),
			want:     map[string]int64{"checkout-worker/metrics/input": 1000, "checkout-worker/metrics/output": 100},
			counting: Counting{PointsCounted: 2},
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

func TestLenientCoverageWarning(t *testing.T) {
	const phrase = "were taken to describe the same service as its spans"
	checkout := source.Resource{ServiceName: "checkout"}
	staging := source.Resource{ServiceName: "checkout", Environment: "staging"}
	prod := source.Resource{ServiceName: "checkout", Environment: "prod"}
	chat := func(r source.Resource) *source.Batch { return batch(of(span(1, 0, "chat", 100, 10), r)) }
	tests := []struct {
		name      string
		countFrom CountFrom
		batch     *source.Batch
		skipped   bool
		warned    bool
	}{
		{"auto: matched through a missing environment", CountAuto, withPoints(chat(staging), metricPoint(checkout, source.KindInput, 500)), true, true},
		{"auto: exact match", CountAuto, withPoints(chat(prod), metricPoint(prod, source.KindInput, 500)), true, false},
		{"spans mode", CountSpans, withPoints(chat(staging), metricPoint(checkout, source.KindInput, 500)), true, true},
		{"metrics mode", CountMetrics, withPoints(chat(staging), metricPoint(checkout, source.KindInput, 500)), false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{CountFrom: tt.countFrom})
			if skipped := res.Counting.PointsNotSelected == 1; skipped != tt.skipped {
				t.Errorf("metrics skipped = %t, want %t (counting %+v)", skipped, tt.skipped, res.Counting)
			}
			if !tt.warned {
				noWarningWith(t, res.Warnings, phrase)
				return
			}
			if w := warningWith(t, res.Warnings, phrase); !strings.Contains(w, "environment=staging") || !strings.Contains(w, `"checkout"`) {
				t.Errorf("warning %q does not name the service and the spans' environment", w)
			}
		})
	}
}

func TestConventionsFromSpansApplyToMetrics(t *testing.T) {
	e, f := [16]byte{0xe}, [16]byte{0xf}
	s := span(1, 0, "chat", 100, 0)
	s.Emitter, s.Tokens.CacheRead = e, 900
	from := func(p source.Point, emitter [16]byte) source.Point {
		p.Emitter, p.Series = emitter, hash16(p.Series, emitter)
		return p
	}
	res := run(t, withPoints(batch(s),
		from(metricPoint(svcB, source.KindInput, 1000), e), from(metricPoint(svcB, source.KindCacheRead, 300), e),
		from(metricPoint(svcB, source.KindInput, 1000), f), from(metricPoint(svcB, source.KindCacheRead, 300), f),
	), Options{CountFrom: CountMetrics})
	want := map[pricing.TokenType]int64{pricing.Input: 1000 + 700, pricing.CacheRead: 600}
	if got := tokensByType(res.Rows); !reflect.DeepEqual(got, want) {
		t.Errorf("tokens = %v, want %v (emitter e's metrics not reduced, f's reduced)", got, want)
	}
	if res.Counting.SpansNotSelected != 1 || res.Counting.SpansCounted != 0 {
		t.Errorf("counting = %+v, want the span not selected", res.Counting)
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

func TestRedeliveredSpanCopiesThatDisagree(t *testing.T) {
	const phrase = "re-delivered with different content"
	low, high := span(1, 0, "chat", 100, 10), span(1, 0, "chat", 999, 10)
	for _, tt := range []struct {
		name  string
		batch *source.Batch
	}{
		{"lower copy first", batch(low, high)},
		{"higher copy first", batch(high, low)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{})
			if got := inputByService(res.Rows); got["a"] != 999 {
				t.Errorf("input = %v, want the copy with the most tokens (999) whatever the order", got)
			}
			if w := warningWith(t, res.Warnings, phrase); !hasNumber(w, 1) {
				t.Errorf("warning %q does not name 1 span", w)
			}
		})
	}
	t.Run("identical copies are not warned about", func(t *testing.T) {
		noWarningWith(t, run(t, batch(low, low), Options{}).Warnings, phrase)
	})
}

func TestSpanEndingAtMidnightBooksOnTheDayThatEnded(t *testing.T) {
	midnight := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	s := span(1, 0, "chat", 100, 10)
	s.End = midnight
	for _, r := range run(t, batch(s), Options{}).Rows {
		if r.Day != "2026-03-01" {
			t.Errorf("row booked on %s, want 2026-03-01", r.Day)
		}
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

func TestResponseDedupKeepsTheCallerKnownFromTheTrace(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 3, 1, 10, 0, s, 0, time.UTC) }
	timed := func(s source.Span, start, end int) source.Span { s.Start, s.End = at(start), at(end); return s }
	gateway := func(n, parent, trace byte, start, end int) source.Span {
		return timed(of(withResponse(inTrace(span(n, parent, "chat", 1000, 100), trace), "R"), svcB), start, end)
	}
	other := func(n, trace byte, r source.Resource, start, end int) source.Span {
		return timed(of(withResponse(inTrace(span(n, 0, "chat", 1000, 100), trace), "R"), r), start, end)
	}
	charged := func(service string) map[string]int64 {
		return map[string]int64{service + "/openai/gpt-test/input": 1000, service + "/openai/gpt-test/output": 100}
	}
	tests := []struct {
		name       string
		batch      *source.Batch
		want       map[string]int64
		duplicates int
	}{
		{
			// The gateway logs the response a second time in a trace of its own, and that
			// span happens to enclose the first: the app is still the caller.
			name: "a later span of the gateway itself does not take the call back",
			batch: batch(
				timed(of(span(1, 0, "chat", 1000, 100), svcA), 0, 5),
				gateway(2, 1, 1, 2, 3),
				gateway(3, 0, 2, 1, 4),
			),
			want: charged("a"), duplicates: 1,
		},
		{
			name:  "an enclosing span of the same service changes nothing",
			batch: batch(gateway(1, 0, 1, 2, 3), gateway(2, 0, 2, 1, 4)),
			want:  charged("b"), duplicates: 1,
		},
		{
			name:  "of two enclosing services the widest is the caller, also when they end together",
			batch: batch(gateway(1, 0, 1, 3, 4), other(2, 2, svcA, 2, 5), other(3, 3, svcC, 0, 5)),
			want:  charged("c"), duplicates: 2,
		},
		{
			name:  "of two enclosing services the widest is the caller, whichever ends first",
			batch: batch(gateway(1, 0, 1, 3, 4), other(2, 2, svcC, 0, 5), other(3, 3, svcA, 2, 6)),
			want:  charged("c"), duplicates: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{})
			if got := rowsBy(res.Rows); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("rows = %v\nwant   %v", got, tt.want)
			}
			if c := res.Counting; c.SpansCounted != 1 || c.DuplicateResponses != tt.duplicates {
				t.Errorf("counting = %+v, want one call and %d duplicate responses", c, tt.duplicates)
			}
		})
	}
}

// An application whose client follows the spec (input includes cached tokens) behind a
// gateway that passes the provider's numbers through (input without them): the usual
// prompt-caching setup. The two describe the same tokens.
func TestInclusiveCallerOverExclusiveGateway(t *testing.T) {
	app := of(span(1, 0, "chat", 10_000, 500), svcA)
	app.Tokens.CacheRead = 8000
	gateway := withResponse(of(span(2, 1, "chat", 2000, 500), svcB), "R")
	gateway.Tokens.CacheRead = 8000

	res := run(t, batch(app, gateway), Options{})

	want := map[string]int64{"a/openai/gpt-test/input": 2000, "a/openai/gpt-test/cache_read": 8000, "a/openai/gpt-test/output": 500}
	if got := rowsBy(res.Rows); !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %v\nwant   %v", got, want)
	}
	noWarningWith(t, res.Warnings, "report more tokens than the calls counted beneath them")
	// The gateway is the one that reports exclusive totals, not the service charged for them.
	if w := warningWith(t, res.Warnings, "totals that exclude cached or reasoning tokens were reported by"); !strings.Contains(w, "reported by b;") {
		t.Errorf("warning %q should name the reporting service b, not the charged one", w)
	}
}

func TestMetricsModeReportsNoSpanSelection(t *testing.T) {
	b := batch(of(span(1, 0, "chat", 1000, 100), svcA), withResponse(of(span(2, 1, "chat", 1000, 100), svcB), "R"))

	c := run(t, b, Options{CountFrom: CountMetrics}).Counting

	if c.UsageSpans != 2 || c.SpansNotSelected != 1 {
		t.Errorf("usage spans = %d, not selected = %d; want 2 and 1", c.UsageSpans, c.SpansNotSelected)
	}
	if c.SpansCounted != 0 || c.WrapperSpans != 0 || c.AggregateSpans != 0 || c.DownstreamSpans != 0 || c.DuplicateSpans != 0 || c.DuplicateResponses != 0 {
		t.Errorf("counting = %+v: spans were not used, so nothing about their selection should be reported", c)
	}
}

func TestSkippedFileInputIsReported(t *testing.T) {
	b := batch(span(1, 0, "chat", 100, 10))
	b.Stats.TruncatedRequests = 2
	b.Stats.EmptyFiles = 3
	res := run(t, b, Options{})
	if res.Counting.TruncatedRequests != 2 || res.Counting.EmptyFiles != 3 {
		t.Errorf("counting = %+v, want 2 truncated requests and 3 empty files", res.Counting)
	}
	for _, want := range []string{
		"INCOMPLETE: 2 OTLP requests cut off at the end of a file were skipped (the file was still being written or was rotated mid-write); their usage is missing from this result",
		"3 input files held no OTLP export requests and were skipped",
	} {
		if !slices.Contains(res.Warnings, want) {
			t.Errorf("warnings = %q, want %q", res.Warnings, want)
		}
	}
}

func TestRejectedRequestsWarningSaysUsageMayBeMissing(t *testing.T) {
	b := batch(span(1, 0, "chat", 100, 10))
	b.Stats.RejectedRequests = 4
	res := run(t, b, Options{})
	want := "INCOMPLETE: 4 OTLP requests were refused (capture full, too large, unsupported, malformed or unreadable); their usage may be missing from this result"
	if !slices.Contains(res.Warnings, want) {
		t.Errorf("warnings = %q, want %q", res.Warnings, want)
	}
}

// The cost check prices each counted call on its own, as the totals price it, and compares
// that with the cost the call's span reported.
func TestCostCheck(t *testing.T) {
	withCost := func(s source.Span, cost string) source.Span { s.ReportedCost = cost; return s }
	cached := span(5, 0, "chat", 1_000_000, 0)
	cached.Tokens.CacheRead = 400_000
	unknown := span(4, 0, "chat", 1_000_000, 0)
	unknown.ResponseModel = "not-in-table"
	res := run(t, batch(
		withCost(span(1, 0, "chat", 1_000_000, 0), "2"),     // priced 2: matches
		withCost(span(2, 0, "chat", 1_000_000, 0), "3"),     // priced 2: differs
		withCost(span(3, 0, "chat", 1_000_000, 0), "2.001"), // within 0.1%: matches
		withCost(unknown, "1"),                              // no price entry
		withCost(cached, "1.4"),                             // 600k input at 2 and 400k cached at 0.5
		span(6, 0, "chat", 1_000_000, 0),                    // reports no cost: not checked
	), Options{})

	cc := res.CostCheck
	if cc.Calls != 4 || cc.Differ != 1 || cc.Unpriced != 1 ||
		pricing.Decimal(cc.Reported) != "8.401" || pricing.Decimal(cc.Priced) != "7.4" {
		t.Errorf("cost check = %d calls, %d differ, %d unpriced, reported %s, priced %s; want 4, 1, 1, 8.401, 7.4",
			cc.Calls, cc.Differ, cc.Unpriced, pricing.Decimal(cc.Reported), pricing.Decimal(cc.Priced))
	}
	w := warningWith(t, res.Warnings, "COST CHECK")
	if !strings.Contains(w, "openai/gpt-test") || !strings.Contains(w, "1 of 4 calls") {
		t.Errorf("warning %q should name openai/gpt-test and 1 of 4 calls", w)
	}

	none := run(t, batch(span(1, 0, "chat", 1_000_000, 0)), Options{})
	if none.CostCheck.Calls != 0 || none.CostCheck.Unpriced != 0 {
		t.Errorf("cost check without reported costs = %+v, want empty", none.CostCheck)
	}
	noWarningWith(t, none.Warnings, "COST CHECK")
}

// A call reported as free (a free model, or BYOK billed elsewhere) matches only a zero price.
func TestCostCheckReportedZero(t *testing.T) {
	p, err := pricing.Parse([]byte(testPrices + "  - {provider: openai, model: free-test, input: 0, output: 0}\n"))
	if err != nil {
		t.Fatal(err)
	}
	free := span(2, 0, "chat", 1_000_000, 0)
	free.ResponseModel, free.ReportedCost = "free-test", "0"
	paid := span(1, 0, "chat", 1_000_000, 0)
	paid.ReportedCost = "0"

	res := run(t, batch(paid, free), Options{Prices: p})

	if cc := res.CostCheck; cc.Calls != 2 || cc.Differ != 1 {
		t.Errorf("cost check = %d calls, %d differ; want 2, 1", cc.Calls, cc.Differ)
	}
	warningWith(t, res.Warnings, "COST CHECK openai/gpt-test")
	noWarningWith(t, res.Warnings, "COST CHECK openai/free-test")
}

// Haiku 5.5 costs five times as much for prompts over 100,000 tokens, cached ones included.
func TestLongPromptsAreWarnedAbout(t *testing.T) {
	tbl, err := pricing.Parse([]byte("version: v\ncurrency: USD\nunit: per_1m_tokens\nmodels:\n" +
		"  - {provider: openai, model: gpt-test, input: 1, output: 1, cache_read: 1, long_context_over: 1000}\n"))
	if err != nil {
		t.Fatal(err)
	}
	exclusive := of(withCacheRead(span(4, 0, "chat", 100, 10), 950), svcB) // 1050 with the cached ones
	res := run(t, batch(span(1, 0, "chat", 1000, 5000), span(2, 0, "chat", 1001, 10), span(3, 0, "chat", 9000, 10), exclusive), Options{Prices: tbl})
	if w := warningWith(t, res.Warnings, "LONG PROMPTS"); !strings.Contains(w, "openai/gpt-test: 3 calls") || !hasNumber(w, 1000) {
		t.Errorf("warning %q does not name openai/gpt-test, 3 calls and the limit", w)
	}
	noWarningWith(t, run(t, batch(span(1, 0, "chat", 1000, 5000)), Options{Prices: tbl}).Warnings, "LONG PROMPTS")
	// An agent's span without its calls: the sum says nothing about the size of one prompt.
	noWarningWith(t, run(t, batch(span(1, 0, "invoke_agent", 5000, 10)), Options{Prices: tbl}).Warnings, "LONG PROMPTS")
}

// A response ID that two providers claim does not say whose call the unnamed one is.
func TestResponseOfTwoProvidersNamesNone(t *testing.T) {
	named := func(n byte, provider string) source.Span {
		s := inTrace(withResponse(span(n, 0, "chat", 1000, 100), "R"), n)
		s.Provider = provider
		return s
	}
	b := batch(named(1, "openai"), named(2, "anthropic"), named(3, ""))
	for order, b := range map[string]*source.Batch{"in order": b, "reversed": reversed(b)} {
		unnamed := 0
		for _, r := range run(t, b, Options{}).Rows {
			if r.Provider == Unknown {
				unnamed++
			}
		}
		if unnamed == 0 {
			t.Errorf("%s: the call without a provider was given one", order)
		}
	}
}
