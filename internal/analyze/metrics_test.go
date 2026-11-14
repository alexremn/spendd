package analyze

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

var metricT0 = time.Date(2026, 11, 10, 11, 0, 0, 0, time.UTC)

// minute returns metricT0 plus n minutes.
func minute(n int) time.Time { return metricT0.Add(time.Duration(n) * time.Minute) }

// point builds an input-token point of service a, openai/gpt-test, in the given series.
func point(series byte, start, at time.Time, value float64, cumulative bool) source.Point {
	return source.Point{
		Resource: svcA, Family: source.FamilyUsage, Kind: source.KindInput,
		Provider: "openai", ResponseModel: "gpt-test",
		Series: [16]byte{series}, Start: start, Time: at, Value: value, Cumulative: cumulative,
	}
}

func cumulative(series byte, start, at time.Time, value float64) source.Point {
	return point(series, start, at, value, true)
}

func delta(at time.Time, value float64) source.Point {
	return point(1, at.Add(-time.Minute), at, value, false)
}

// legacy turns p into a deprecated gen_ai.client.token.usage point of res.
func legacy(p source.Point, res source.Resource) source.Point {
	p.Family, p.Deprecated, p.Resource, p.Series = source.FamilyLegacy, true, res, [16]byte{0xff}
	return p
}

func metricTotal(res source.Resource, day string, t source.Tokens) usage {
	return usage{res: res, provider: "openai", model: "gpt-test", day: day, tokens: t}
}

func TestMetricUsage(t *testing.T) {
	start := minute(-1)
	newStart := minute(1).Add(30 * time.Second)
	midnight := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	withKind := func(p source.Point, k source.Kind) source.Point { p.Kind, p.Series = k, [16]byte{byte(k)}; return p }
	withModels := func(p source.Point, request, response string) source.Point {
		p.RequestModel, p.ResponseModel = request, response
		return p
	}
	onB := func(p source.Point) source.Point { p.Resource, p.Series = svcB, [16]byte{0xb}; return p }
	embeddings := func(p source.Point) source.Point { p.Embeddings, p.Series[1] = true, 0xe; return p }

	tests := []struct {
		name     string
		points   []source.Point
		skip     func(source.Resource) bool
		want     []usage
		counting Counting
		warning  string // expected substring of the only warning; "" for none
	}{
		{
			name:     "delta points are summed",
			points:   []source.Point{delta(minute(0), 100), delta(minute(1), 50)},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 150})},
			counting: Counting{PointsCounted: 2},
		},
		{
			name:     "cumulative points become deltas",
			points:   []source.Point{cumulative(1, start, minute(0), 100), cumulative(1, start, minute(1), 250), cumulative(1, start, minute(2), 400)},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 400})},
			counting: Counting{PointsCounted: 3},
		},
		{
			name:     "cumulative points out of order are put in time order",
			points:   []source.Point{cumulative(1, start, minute(2), 400), cumulative(1, start, minute(0), 100), cumulative(1, start, minute(1), 250)},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 400})},
			counting: Counting{PointsCounted: 3},
		},
		{
			// The value after the restart is higher, so only the start time reveals the reset.
			name: "new start time is a reset",
			points: []source.Point{
				cumulative(1, start, minute(0), 100), cumulative(1, start, minute(1), 300),
				cumulative(1, newStart, minute(2), 350), cumulative(1, newStart, minute(3), 400),
			},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 300 + 400})},
			counting: Counting{PointsCounted: 4},
		},
		{
			name: "lower value is a reset",
			points: []source.Point{
				cumulative(1, start, minute(0), 100), cumulative(1, start, minute(1), 300),
				cumulative(1, start, minute(2), 40), cumulative(1, start, minute(3), 90),
			},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 300 + 90})},
			counting: Counting{PointsCounted: 4},
		},
		{
			name:     "re-delivered delta point is counted once",
			points:   []source.Point{delta(minute(0), 100), delta(minute(0), 100), delta(minute(1), 50)},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 150})},
			counting: Counting{PointsCounted: 2, DuplicatePoints: 1},
		},
		{
			name: "re-delivered cumulative points are counted once",
			points: []source.Point{
				cumulative(1, start, minute(0), 100), cumulative(1, start, minute(1), 250),
				cumulative(1, start, minute(1), 250), cumulative(1, start, minute(0), 100),
			},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 250})},
			counting: Counting{PointsCounted: 2, DuplicatePoints: 2},
		},
		{
			name: "series are differenced separately",
			points: []source.Point{
				cumulative(1, start, minute(0), 100), cumulative(2, start, minute(0), 50),
				cumulative(1, start, minute(1), 200), cumulative(2, start, minute(1), 60),
			},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 200 + 60})},
			counting: Counting{PointsCounted: 4},
		},
		{
			name: "point after midnight UTC books on the next day",
			points: []source.Point{
				cumulative(1, midnight.Add(-2*time.Minute), midnight.Add(-time.Minute), 100),
				cumulative(1, midnight.Add(-2*time.Minute), midnight.Add(time.Minute), 250),
			},
			want: []usage{
				metricTotal(svcA, "2026-11-10", source.Tokens{Input: 100}),
				metricTotal(svcA, "2026-11-11", source.Tokens{Input: 150}),
			},
			counting: Counting{PointsCounted: 2},
		},
		{
			name: "each kind lands in its own total",
			points: []source.Point{
				withKind(delta(minute(0), 1000), source.KindInput), withKind(delta(minute(0), 500), source.KindOutput),
				withKind(delta(minute(0), 400), source.KindCacheRead), withKind(delta(minute(0), 100), source.KindCacheWrite),
				withKind(delta(minute(0), 50), source.KindReasoning),
			},
			want: []usage{metricTotal(svcA, "2026-11-10", source.Tokens{
				Input: 1000, Output: 500, CacheRead: 400, CacheWrite: 100, Reasoning: 50,
			})},
			counting: Counting{PointsCounted: 5},
		},
		{
			name:     "response model is preferred, request model is the fallback",
			points:   []source.Point{withModels(delta(minute(0), 10), "alias", "gpt-test"), withModels(delta(minute(1), 5), "gpt-test", "")},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 15})},
			counting: Counting{PointsCounted: 2},
		},
		{
			name:     "deprecated family is dropped when the service reports the current one",
			points:   []source.Point{delta(minute(0), 100), legacy(delta(minute(0), 100), svcA)},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 100})},
			counting: Counting{PointsCounted: 1, PointsNotSelected: 1},
			warning:  `service "a": deprecated gen_ai.client.token.usage ignored`,
		},
		{
			name:   "deprecated family is kept for a service without the current one",
			points: []source.Point{delta(minute(0), 100), legacy(delta(minute(0), 70), svcB)},
			want: []usage{
				metricTotal(svcA, "2026-11-10", source.Tokens{Input: 100}),
				metricTotal(svcB, "2026-11-10", source.Tokens{Input: 70}),
			},
			counting: Counting{PointsCounted: 2, DeprecatedPoints: 1},
		},
		{
			name:     "new embeddings histogram does not drop deprecated chat tokens",
			points:   []source.Point{embeddings(delta(minute(0), 300)), legacy(delta(minute(0), 70), svcA)},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 370})},
			counting: Counting{PointsCounted: 2, DeprecatedPoints: 1},
		},
		{
			name:     "new inference counters do not drop deprecated embeddings tokens",
			points:   []source.Point{delta(minute(0), 100), embeddings(legacy(delta(minute(0), 30), svcA))},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 130})},
			counting: Counting{PointsCounted: 2, DeprecatedPoints: 1},
		},
		{
			name:     "dual-emitted embeddings are counted once",
			points:   []source.Point{embeddings(delta(minute(0), 300)), embeddings(legacy(delta(minute(0), 300), svcA))},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 300})},
			counting: Counting{PointsCounted: 1, PointsNotSelected: 1},
			warning:  `service "a": deprecated gen_ai.client.token.usage ignored for embeddings because gen_ai.client.embeddings.operation.input_tokens is present`,
		},
		{
			name:     "skipped resources are not counted",
			points:   []source.Point{delta(minute(0), 100), delta(minute(1), 100), onB(delta(minute(0), 30))},
			skip:     func(r source.Resource) bool { return r == svcA },
			want:     []usage{metricTotal(svcB, "2026-11-10", source.Tokens{Input: 30})},
			counting: Counting{PointsCounted: 1, PointsNotSelected: 2},
		},
		{
			name:     "fractional values are summed before rounding",
			points:   []source.Point{delta(minute(0), 10.3), delta(minute(1), 10.3)},
			want:     []usage{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 21})},
			counting: Counting{PointsCounted: 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			skip := tt.skip
			if skip == nil {
				skip = func(source.Resource) bool { return false }
			}
			var c Counting
			warn := newWarnings()
			got, err := metricUsage(tt.points, skip, &c, warn, &Result{})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("usage = %+v\nwant    %+v", got, tt.want)
			}
			if c != tt.counting {
				t.Errorf("counting = %+v\nwant       %+v", c, tt.counting)
			}
			ws := warn.sorted()
			if (tt.warning == "") != (len(ws) == 0) || (tt.warning != "" && (len(ws) != 1 || !strings.Contains(ws[0], tt.warning))) {
				t.Errorf("warnings = %q, want one containing %q", ws, tt.warning)
			}
		})
	}
}

func TestMetricUsageEarlyStartWarning(t *testing.T) {
	previousDay := minute(-24 * 60)
	ofKind := func(p source.Point, k source.Kind) source.Point { p.Kind, p.Series[1] = k, byte(k); return p }
	warning := func(series int, tokens string) []string {
		return []string{fmt.Sprintf("%d cumulative metric series started before the first day they were observed; their initial values (%s input and output tokens) are booked on that day and may include earlier usage", series, tokens)}
	}
	tests := []struct {
		name   string
		points []source.Point
		want   []string
	}{
		{
			name:   "start on the same day",
			points: []source.Point{cumulative(1, minute(-1), minute(0), 100), cumulative(1, minute(-1), minute(1), 150)},
		},
		{
			name: "start on the previous day sums input and output only",
			points: []source.Point{
				cumulative(1, previousDay, minute(0), 1000), cumulative(1, previousDay, minute(1), 1500),
				ofKind(cumulative(1, previousDay, minute(0), 200), source.KindOutput),
				ofKind(cumulative(1, previousDay, minute(0), 400), source.KindCacheRead),
			},
			want: warning(3, "1200"),
		},
		{
			name:   "zero start",
			points: []source.Point{cumulative(1, time.Time{}, minute(0), 100)},
			want:   warning(1, "100"),
		},
		{
			name: "reset inside a series does not trigger it",
			points: []source.Point{
				cumulative(1, minute(-1), minute(0), 100), cumulative(1, time.Time{}, minute(1), 50),
				cumulative(1, previousDay, minute(2), 10),
			},
		},
		{
			name:   "zero initial value holds no earlier usage",
			points: []source.Point{cumulative(1, previousDay, minute(0), 0), cumulative(1, previousDay, minute(1), 100)},
		},
		{
			name:   "delta series never trigger it",
			points: []source.Point{point(1, previousDay, minute(0), 100, false)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warn := newWarnings()
			if _, err := metricUsage(tt.points, func(source.Resource) bool { return false }, &Counting{}, warn, &Result{}); err != nil {
				t.Fatal(err)
			}
			if got := warn.sorted(); !slices.Equal(got, tt.want) {
				t.Errorf("warnings = %q\nwant       %q", got, tt.want)
			}
		})
	}
}

func TestMetricUsageUnrepresentableTotal(t *testing.T) {
	tests := []struct {
		name   string
		points []source.Point
	}{
		{"one value above int64", []source.Point{delta(minute(0), 1e19)}},
		{"sum above int64", []source.Point{delta(minute(0), 6e18), delta(minute(1), 6e18)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := metricUsage(tt.points, func(source.Resource) bool { return false }, &Counting{}, newWarnings(), &Result{})
			if err == nil || !strings.Contains(err.Error(), "not a representable token count") {
				t.Fatalf("err = %v, want unrepresentable count error", err)
			}
		})
	}
}

func TestMetricUsageIsDeterministic(t *testing.T) {
	var points []source.Point
	for i := 0; i < 60; i++ {
		p := point(byte(i%9), time.Time{}, minute(i*61), 0.1*float64(i)+1.0/3, false)
		p.Resource.ServiceName = string(rune('a' + i%5))
		points = append(points, p)
	}
	usageOf := func(points []source.Point) []usage {
		got, err := metricUsage(points, func(source.Resource) bool { return false }, &Counting{}, newWarnings(), &Result{})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := usageOf(points)
	if !slices.IsSortedFunc(first, func(a, b usage) int {
		return strings.Compare(a.res.ServiceName+" "+a.day, b.res.ServiceName+" "+b.day)
	}) {
		t.Errorf("usage is not sorted by service and day: %+v", first)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for n := 0; n < 20; n++ {
		shuffled := slices.Clone(points)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if again := usageOf(shuffled); !slices.Equal(first, again) {
			t.Fatalf("usage differs with input order:\n%+v\n%+v", first, again)
		}
	}
}

// withPoints adds token metric points to b.
func withPoints(b *source.Batch, points ...source.Point) *source.Batch {
	b.Points = append(b.Points, points...)
	b.Stats.PointsSeen += len(points)
	return b
}

// metricPoint is a delta point on day1 for res, in a series of its own per resource and kind.
func metricPoint(res source.Resource, kind source.Kind, value float64) source.Point {
	p := point(0, day1.Add(-time.Minute), day1, value, false)
	p.Resource, p.Kind, p.Series = res, kind, [16]byte{res.ServiceName[0], byte(kind)}
	return p
}

// rowTokens sums row tokens by "service/signal/token type".
func rowTokens(rows []Row) map[string]int64 {
	m := map[string]int64{}
	for _, r := range rows {
		m[fmt.Sprintf("%s/%s/%s", r.Service, r.Signal, r.TokenType)] += r.Tokens
	}
	return m
}

func TestRunSelectsSignalPerService(t *testing.T) {
	tests := []struct {
		name      string
		countFrom CountFrom
		batch     *source.Batch
		want      map[string]int64
		counting  Counting // only the point and span selection fields are compared
	}{
		{
			name:      "service with spans and metrics uses spans in auto",
			countFrom: CountAuto,
			batch:     withPoints(batch(span(1, 0, "chat", 100, 10)), metricPoint(svcA, source.KindInput, 999)),
			want:      map[string]int64{"a/spans/input": 100, "a/spans/output": 10},
			counting:  Counting{SpansCounted: 1, PointsNotSelected: 1},
		},
		{
			name:      "metrics-only service uses metrics in auto",
			countFrom: CountAuto,
			batch:     withPoints(batch(span(1, 0, "chat", 100, 10)), metricPoint(svcB, source.KindInput, 500)),
			want:      map[string]int64{"a/spans/input": 100, "a/spans/output": 10, "b/metrics/input": 500},
			counting:  Counting{SpansCounted: 1, PointsCounted: 1},
		},
		{
			name:      "count-from metrics forces metrics for a service with spans",
			countFrom: CountMetrics,
			batch:     withPoints(batch(span(1, 0, "chat", 100, 10)), metricPoint(svcA, source.KindInput, 999)),
			want:      map[string]int64{"a/metrics/input": 999},
			counting:  Counting{SpansNotSelected: 1, PointsCounted: 1},
		},
		{
			name:      "count-from spans drops all points",
			countFrom: CountSpans,
			batch:     withPoints(batch(span(1, 0, "chat", 100, 10)), metricPoint(svcB, source.KindInput, 500)),
			want:      map[string]int64{"a/spans/input": 100, "a/spans/output": 10},
			counting:  Counting{SpansCounted: 1, PointsNotSelected: 1},
		},
		{
			name:      "metric totals are split into billable types",
			countFrom: CountAuto,
			batch:     withPoints(&source.Batch{}, metricPoint(svcB, source.KindInput, 1000), metricPoint(svcB, source.KindCacheRead, 400)),
			want:      map[string]int64{"b/metrics/input": 600, "b/metrics/cache_read": 400},
			counting:  Counting{PointsCounted: 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{CountFrom: tt.countFrom})
			got := rowTokens(res.Rows)
			if len(got) != len(tt.want) {
				t.Errorf("rows = %v, want %v", got, tt.want)
			}
			for k, n := range tt.want {
				if got[k] != n {
					t.Errorf("%s = %d, want %d (rows %v)", k, got[k], n, got)
				}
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

func TestRunMetricsPricedAndWindowed(t *testing.T) {
	late := metricPoint(svcB, source.KindOutput, 1_000_000)
	late.Time = day1.Add(time.Hour)
	res := run(t, withPoints(&source.Batch{}, metricPoint(svcB, source.KindInput, 1_000_000), late), Options{})

	if !res.Start.Equal(day1) || !res.End.Equal(late.Time) {
		t.Errorf("window = %v .. %v, want %v .. %v", res.Start, res.End, day1, late.Time)
	}
	costs := map[pricing.TokenType]string{}
	for _, r := range res.Rows {
		if r.Signal != SignalMetrics {
			t.Errorf("row signal = %q, want %q", r.Signal, SignalMetrics)
		}
		costs[r.TokenType] = pricing.Decimal(r.Cost)
	}
	if costs[pricing.Input] != "2" || costs[pricing.Output] != "10" || len(costs) != 2 {
		t.Errorf("costs = %v, want input 2 and output 10", costs)
	}
}

func TestRunSamplingCrossCheck(t *testing.T) {
	// Metric points arrive an hour after the span: if the check leaked into the result,
	// the window would grow.
	ignored := func(res source.Resource, kind source.Kind, value float64) source.Point {
		p := metricPoint(res, kind, value)
		p.Time = day1.Add(time.Hour)
		return p
	}
	spansAnd := func(points ...source.Point) *source.Batch {
		return withPoints(batch(span(1, 0, "chat", 1000, 100)), points...)
	}
	const twice = `service "a": spans report 1000 input / 100 output tokens but metrics report 2000 / 200; spans may be sampled or metrics double-emitted; compare with --count-from metrics`

	tests := []struct {
		name      string
		countFrom CountFrom
		batch     *source.Batch
		want      []string
	}{
		{"equal totals", CountAuto, spansAnd(ignored(svcA, source.KindInput, 1000), ignored(svcA, source.KindOutput, 100)), nil},
		{"metrics twice the spans", CountAuto, spansAnd(ignored(svcA, source.KindInput, 2000), ignored(svcA, source.KindOutput, 200)), []string{twice}},
		{"within 5 percent", CountAuto, spansAnd(ignored(svcA, source.KindInput, 1040), ignored(svcA, source.KindOutput, 96)), nil},
		{
			"only output differs", CountAuto, spansAnd(ignored(svcA, source.KindInput, 1000), ignored(svcA, source.KindOutput, 300)),
			[]string{`service "a": spans report 1000 input / 100 output tokens but metrics report 1000 / 300; spans may be sampled or metrics double-emitted; compare with --count-from metrics`},
		},
		{"output is not compared when metrics report only input", CountAuto, spansAnd(ignored(svcA, source.KindInput, 1000)), nil},
		{"count-from spans never warns", CountSpans, spansAnd(ignored(svcA, source.KindInput, 2000), ignored(svcA, source.KindOutput, 200)), nil},
		{"count-from metrics never warns", CountMetrics, spansAnd(ignored(svcA, source.KindInput, 2000), ignored(svcA, source.KindOutput, 200)), nil},
		{"metrics-only service never warns", CountAuto, spansAnd(ignored(svcB, source.KindInput, 5000)), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{CountFrom: tt.countFrom})
			if !slices.Equal(res.Warnings, tt.want) {
				t.Errorf("warnings = %q\nwant       %q", res.Warnings, tt.want)
			}
		})
	}

	// The check reads the ignored points without counting them.
	res := run(t, spansAnd(ignored(svcA, source.KindInput, 2000), ignored(svcA, source.KindOutput, 200)), Options{})
	got := rowTokens(res.Rows)
	c := res.Counting
	if len(got) != 2 || got["a/spans/input"] != 1000 || got["a/spans/output"] != 100 {
		t.Errorf("rows = %v, want spans input 1000 and output 100 only", got)
	}
	if c.PointsCounted != 0 || c.PointsNotSelected != 2 || c.DuplicatePoints != 0 || c.DeprecatedPoints != 0 {
		t.Errorf("counting = %+v, want both points not selected", c)
	}
	if !res.End.Equal(day1) {
		t.Errorf("window end = %v, want %v", res.End, day1)
	}
}
