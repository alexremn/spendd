package analyze

import (
	"bytes"
	"cmp"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

var metricT0 = time.Date(2026, 11, 10, 11, 0, 0, 0, time.UTC)

// minute returns metricT0 plus n minutes.
func minute(n int) time.Time { return metricT0.Add(time.Duration(n) * time.Minute) }

// point builds an input-token point of service a, openai/gpt-test, scope "sdk", in the
// given series.
func point(series byte, start, at time.Time, value float64, cumulative bool) source.Point {
	return source.Point{
		Resource: svcA, Emitter: emitter(svcA), Scope: "sdk", Family: source.FamilyUsage, Kind: source.KindInput,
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

// onResource moves p to res, with res's emitter and a series of its own.
func onResource(p source.Point, res source.Resource) source.Point {
	p.Resource, p.Emitter, p.Series = res, emitter(res), hash16(p.Series, res)
	return p
}

// legacy turns p into a deprecated gen_ai.client.token.usage point of res.
func legacy(p source.Point, res source.Resource) source.Point {
	p = onResource(p, res)
	p.Family, p.Deprecated, p.Series = source.FamilyLegacy, true, hash16(p.Series, "legacy")
	return p
}

func recordOf(res source.Resource, provider, day string, t source.Tokens) record {
	return record{res: res, origin: res.ServiceName, emitter: emitter(res), provider: provider, model: "gpt-test", day: day, tokens: t}
}

func metricTotal(res source.Resource, day string, t source.Tokens) record {
	return recordOf(res, "openai", day, t)
}

func noSkip(source.Resource) bool { return false }

// convert runs metricUsage over points with nothing skipped.
func convert(t *testing.T, points []source.Point) ([]record, Counting, []string) {
	t.Helper()
	var c Counting
	warn := newWarnings()
	got, err := metricUsage(points, noSkip, &c, warn, &Result{})
	if err != nil {
		t.Fatal(err)
	}
	return got, c, warn.sorted()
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
	p.Resource, p.Emitter, p.Kind, p.Series = res, emitter(res), kind, hash16("series", res, kind)
	return p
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
	withProvider := func(p source.Point, provider string) source.Point {
		p.Provider, p.Series = provider, hash16(p.Series, provider)
		return p
	}
	embeddings := func(p source.Point) source.Point {
		p.Embeddings, p.Series = true, hash16(p.Series, "embeddings")
		return p
	}

	tests := []struct {
		name     string
		points   []source.Point
		skip     func(source.Resource) bool
		want     []record
		counting Counting
		warning  []string // substrings of the only warning; nil for no warning
	}{
		{
			name:     "delta points are summed",
			points:   []source.Point{delta(minute(0), 100), delta(minute(1), 50)},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 150})},
			counting: Counting{PointsCounted: 2},
		},
		{
			name:     "cumulative points become deltas",
			points:   []source.Point{cumulative(1, start, minute(0), 100), cumulative(1, start, minute(1), 250), cumulative(1, start, minute(2), 400)},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 400})},
			counting: Counting{PointsCounted: 3},
		},
		{
			name:     "cumulative points out of order are put in time order",
			points:   []source.Point{cumulative(1, start, minute(2), 400), cumulative(1, start, minute(0), 100), cumulative(1, start, minute(1), 250)},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 400})},
			counting: Counting{PointsCounted: 3},
		},
		{
			// The value after the restart is higher, so only the start time reveals it.
			name: "new start time is a new counter",
			points: []source.Point{
				cumulative(1, start, minute(0), 100), cumulative(1, start, minute(1), 300),
				cumulative(1, newStart, minute(2), 350), cumulative(1, newStart, minute(3), 400),
			},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 300 + 400})},
			counting: Counting{PointsCounted: 4},
		},
		{
			name:     "re-delivered delta point is counted once",
			points:   []source.Point{delta(minute(0), 100), delta(minute(0), 100), delta(minute(1), 50)},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 150})},
			counting: Counting{PointsCounted: 2, DuplicatePoints: 1},
			warning:  []string{"1 metric points", "undercounted", "service.instance.id"},
		},
		{
			name:     "delta points for one interval with different values are both counted",
			points:   []source.Point{delta(minute(0), 100), delta(minute(0), 70)},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 170})},
			counting: Counting{PointsCounted: 2},
		},
		{
			name: "re-delivered cumulative points are counted once",
			points: []source.Point{
				cumulative(1, start, minute(0), 100), cumulative(1, start, minute(1), 250),
				cumulative(1, start, minute(1), 250), cumulative(1, start, minute(0), 100),
			},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 250})},
			counting: Counting{PointsCounted: 2, DuplicatePoints: 2},
			warning:  []string{"2 metric points", "undercounted", "service.instance.id"},
		},
		{
			name: "series are differenced separately",
			points: []source.Point{
				cumulative(1, start, minute(0), 100), cumulative(2, start, minute(0), 50),
				cumulative(1, start, minute(1), 200), cumulative(2, start, minute(1), 60),
			},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 200 + 60})},
			counting: Counting{PointsCounted: 4},
		},
		{
			name: "point after midnight UTC books on the next day",
			points: []source.Point{
				cumulative(1, midnight.Add(-2*time.Minute), midnight.Add(-time.Minute), 100),
				cumulative(1, midnight.Add(-2*time.Minute), midnight.Add(time.Minute), 250),
			},
			want: []record{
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
			want: []record{metricTotal(svcA, "2026-11-10", source.Tokens{
				Input: 1000, Output: 500, CacheRead: 400, CacheWrite: 100, Reasoning: 50,
			})},
			counting: Counting{PointsCounted: 5},
		},
		{
			name:     "response model is preferred, request model is the fallback",
			points:   []source.Point{withModels(delta(minute(0), 10), "alias", "gpt-test"), withModels(delta(minute(1), 5), "gpt-test", "")},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 15})},
			counting: Counting{PointsCounted: 2},
		},
		{
			name:     "deprecated family is dropped where the current one reports the same provider",
			points:   []source.Point{delta(minute(0), 100), legacy(delta(minute(0), 100), svcA)},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 100})},
			counting: Counting{PointsCounted: 1, PointsNotSelected: 1},
			warning:  []string{`service "a"`, `"openai"`, source.MetricTokenUsageLegacy},
		},
		{
			name: "deprecated input and output are kept where the current family reports only cache reads",
			points: []source.Point{
				withKind(delta(minute(0), 200), source.KindCacheRead),
				legacy(delta(minute(0), 1000), svcA), legacy(withKind(delta(minute(0), 500), source.KindOutput), svcA),
			},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 1000, Output: 500, CacheRead: 200})},
			counting: Counting{PointsCounted: 3, DeprecatedPoints: 2},
		},
		{
			name: "deprecated family is dropped only for the kinds the current one reports",
			points: []source.Point{
				delta(minute(0), 100),
				legacy(delta(minute(0), 100), svcA), legacy(withKind(delta(minute(0), 40), source.KindOutput), svcA),
			},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 100, Output: 40})},
			counting: Counting{PointsCounted: 2, PointsNotSelected: 1, DeprecatedPoints: 1},
			warning:  []string{`service "a"`, `"openai"`, source.MetricTokenUsageLegacy},
		},
		{
			name:   "deprecated family is kept for a service without the current one",
			points: []source.Point{delta(minute(0), 100), legacy(delta(minute(0), 70), svcB)},
			want: []record{
				metricTotal(svcA, "2026-11-10", source.Tokens{Input: 100}),
				metricTotal(svcB, "2026-11-10", source.Tokens{Input: 70}),
			},
			counting: Counting{PointsCounted: 2, DeprecatedPoints: 1},
		},
		{
			name:   "deprecated family is kept for another provider of the same service",
			points: []source.Point{withProvider(delta(minute(0), 100), "acme"), withProvider(legacy(delta(minute(0), 70), svcA), "other")},
			want: []record{
				recordOf(svcA, "acme", "2026-11-10", source.Tokens{Input: 100}),
				recordOf(svcA, "other", "2026-11-10", source.Tokens{Input: 70}),
			},
			counting: Counting{PointsCounted: 2, DeprecatedPoints: 1},
		},
		{
			name:     "new embeddings histogram does not drop deprecated chat tokens",
			points:   []source.Point{embeddings(delta(minute(0), 300)), legacy(delta(minute(0), 70), svcA)},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 370})},
			counting: Counting{PointsCounted: 2, DeprecatedPoints: 1},
		},
		{
			name:     "new inference counters do not drop deprecated embeddings tokens",
			points:   []source.Point{delta(minute(0), 100), embeddings(legacy(delta(minute(0), 30), svcA))},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 130})},
			counting: Counting{PointsCounted: 2, DeprecatedPoints: 1},
		},
		{
			name:     "dual-emitted embeddings are counted once",
			points:   []source.Point{embeddings(delta(minute(0), 300)), embeddings(legacy(delta(minute(0), 300), svcA))},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 300})},
			counting: Counting{PointsCounted: 1, PointsNotSelected: 1},
			warning:  []string{`service "a"`, `"openai"`, "embeddings"},
		},
		{
			name:     "skipped resources are not counted",
			points:   []source.Point{delta(minute(0), 100), delta(minute(1), 100), onResource(delta(minute(0), 30), svcB)},
			skip:     func(r source.Resource) bool { return r == svcA },
			want:     []record{metricTotal(svcB, "2026-11-10", source.Tokens{Input: 30})},
			counting: Counting{PointsCounted: 1, PointsNotSelected: 2},
		},
		{
			name:     "fractional values are summed before rounding",
			points:   []source.Point{delta(minute(0), 10.3), delta(minute(1), 10.3)},
			want:     []record{metricTotal(svcA, "2026-11-10", source.Tokens{Input: 21})},
			counting: Counting{PointsCounted: 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			skip := tt.skip
			if skip == nil {
				skip = noSkip
			}
			var c Counting
			warn := newWarnings()
			got, err := metricUsage(tt.points, skip, &c, warn, &Result{})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("records = %+v\nwant      %+v", got, tt.want)
			}
			if c != tt.counting {
				t.Errorf("counting = %+v\nwant       %+v", c, tt.counting)
			}
			ws := warn.sorted()
			if len(tt.warning) == 0 {
				if len(ws) != 0 {
					t.Errorf("warnings = %q, want none", ws)
				}
				return
			}
			if len(ws) != 1 {
				t.Fatalf("warnings = %q, want one containing %q", ws, tt.warning)
			}
			for _, sub := range tt.warning {
				if !strings.Contains(ws[0], sub) {
					t.Errorf("warning %q does not contain %q", ws[0], sub)
				}
			}
		})
	}
}

func TestMetricUsageCounterRestarts(t *testing.T) {
	sA, sB := minute(-5), minute(-4)
	decreases := regexp.MustCompile(`decreased\D+(\d+)`)
	tests := []struct {
		name      string
		points    []source.Point
		input     int64 // -1: not checked
		decreases int
	}{
		{
			name: "two processes with their own start times interleave in one series",
			points: []source.Point{
				cumulative(1, sA, minute(10), 100), cumulative(1, sB, minute(11), 50),
				cumulative(1, sA, minute(20), 110), cumulative(1, sB, minute(21), 55),
			},
			input: 165,
		},
		{
			name: "a lower value without a new start time is a restart",
			points: []source.Point{
				cumulative(1, sA, minute(0), 100), cumulative(1, sA, minute(1), 300),
				cumulative(1, sA, minute(2), 40), cumulative(1, sA, minute(3), 90),
			},
			input: 300 + 40 + 50, decreases: 1,
		},
		{
			name: "two processes with the same zero start show as decreases",
			points: []source.Point{
				cumulative(1, time.Time{}, minute(10), 100), cumulative(1, time.Time{}, minute(11), 50),
				cumulative(1, time.Time{}, minute(20), 110), cumulative(1, time.Time{}, minute(21), 55),
			},
			input: -1, decreases: 2,
		},
		{
			name:   "the same instant with another value is another process, counted in full",
			points: []source.Point{cumulative(1, sA, minute(0), 10), cumulative(1, sA, minute(0), 15)},
			input:  10 + 15,
		},
		{
			// Two processes with one start time and aligned timestamps: each value continues
			// the value of the same rank at the previous instant.
			name: "the same instant with different values is processed in value order",
			points: []source.Point{
				cumulative(1, sA, minute(1), 1000), cumulative(1, sA, minute(2), 2000),
				cumulative(1, sA, minute(1), 500), cumulative(1, sA, minute(2), 900),
			},
			input: 1000 + 500 + (2000 - 1000) + (900 - 500),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, c, ws := convert(t, tt.points)
			if c.PointsCounted != len(tt.points) {
				t.Errorf("PointsCounted = %d, want %d", c.PointsCounted, len(tt.points))
			}
			if tt.input >= 0 && (len(got) != 1 || got[0].tokens.Input != tt.input) {
				t.Errorf("records = %+v, want input %d", got, tt.input)
			}
			var found []string
			for _, w := range ws {
				if m := decreases.FindStringSubmatch(w); m != nil {
					found = append(found, m[1])
				}
			}
			switch {
			case tt.decreases == 0 && len(found) > 0:
				t.Errorf("warnings = %q, want no decrease warning", ws)
			case tt.decreases > 0 && (len(found) != 1 || found[0] != strconv.Itoa(tt.decreases)):
				t.Errorf("warnings = %q, want one decrease warning naming %d", ws, tt.decreases)
			}
		})
	}
}

func TestMetricUsageSharedSeriesWarnings(t *testing.T) {
	const (
		sameInstant = "different values at the same instant"
		noStart     = "no start time"
		changed     = "the number of values changed"
	)
	s := minute(-1)
	tests := []struct {
		name   string
		points []source.Point
		phrase string
		count  int64 // 0: no warning with phrase
	}{
		{
			name:   "two values at one instant say processes share the series",
			points: []source.Point{cumulative(1, s, minute(0), 10), cumulative(1, s, minute(0), 15), cumulative(1, s, minute(1), 30)},
			phrase: sameInstant, count: 1,
		},
		{
			name: "processes that miss an export are named",
			points: []source.Point{
				cumulative(1, s, minute(0), 100), cumulative(1, s, minute(0), 10),
				cumulative(1, s, minute(1), 101),
				cumulative(1, s, minute(2), 102), cumulative(1, s, minute(2), 12),
			},
			phrase: changed, count: 2,
		},
		{
			name: "the same processes at every instant are not",
			points: []source.Point{
				cumulative(1, s, minute(0), 10), cumulative(1, s, minute(0), 40),
				cumulative(1, s, minute(1), 45), cumulative(1, s, minute(1), 50),
			},
			phrase: changed,
		},
		{
			name:   "a re-delivery is not two values",
			points: []source.Point{cumulative(1, s, minute(0), 10), cumulative(1, s, minute(0), 10)},
			phrase: sameInstant,
		},
		{
			name:   "cumulative counters without a start time are named",
			points: []source.Point{cumulative(1, time.Time{}, minute(0), 100), cumulative(1, time.Time{}, minute(1), 150), cumulative(2, time.Time{}, minute(0), 5)},
			phrase: noStart, count: 2,
		},
		{
			name:   "cumulative counters with a start time are not",
			points: []source.Point{cumulative(1, s, minute(0), 100), cumulative(1, s, minute(1), 150)},
			phrase: noStart,
		},
		{
			name:   "delta points without a start time are not",
			points: []source.Point{point(1, time.Time{}, minute(0), 100, false)},
			phrase: noStart,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, ws := convert(t, tt.points)
			if tt.count == 0 {
				noWarningWith(t, ws, tt.phrase)
				return
			}
			if w := warningWith(t, ws, tt.phrase); !hasNumber(w, tt.count) || !strings.Contains(w, "service.instance.id") {
				t.Errorf("warning %q does not name %d and service.instance.id", w, tt.count)
			}
		})
	}
}

func TestRunDeprecatedMetricsNextToCurrentCacheReads(t *testing.T) {
	// The current family reports only cache reads; the deprecated one input and output.
	// Both are counted, and the cache reads fit inside the input, so the spec convention holds.
	b := withPoints(&source.Batch{},
		legacy(metricPoint(svcA, source.KindInput, 1000), svcA),
		legacy(metricPoint(svcA, source.KindOutput, 500), svcA),
		metricPoint(svcA, source.KindCacheRead, 200),
	)
	res := run(t, b, Options{})
	want := map[pricing.TokenType]int64{pricing.Input: 800, pricing.CacheRead: 200, pricing.Output: 500}
	if got := tokensByType(res.Rows); !reflect.DeepEqual(got, want) {
		t.Errorf("tokens = %v, want %v", got, want)
	}
	noWarningWith(t, res.Warnings, "exclude cached or reasoning tokens")
}

func TestMetricUsageBackwardsStart(t *testing.T) {
	const phrase = "earlier start time after a later one"
	s := minute(-1)
	tests := []struct {
		name   string
		points []source.Point
		input  int64
		warned bool
	}{
		{
			name: "a counter with an earlier start first seen after a later one ended",
			points: []source.Point{
				cumulative(1, s, minute(1), 100), cumulative(1, s, minute(2), 150),
				cumulative(1, s.Add(-time.Second), minute(3), 200),
			},
			input: 150 + 200, warned: true,
		},
		{
			name: "a restart: later start, observed later",
			points: []source.Point{
				cumulative(1, s, minute(1), 100), cumulative(1, s, minute(2), 150),
				cumulative(1, minute(2).Add(30*time.Second), minute(3), 20),
			},
			input: 150 + 20,
		},
		{
			name: "two replicas interleaved in one series",
			points: []source.Point{
				cumulative(1, s, minute(10), 100), cumulative(1, s.Add(time.Second), minute(11), 50),
				cumulative(1, s, minute(20), 110), cumulative(1, s.Add(time.Second), minute(21), 55),
			},
			input: 110 + 55,
		},
		{
			// The earliest start is first seen after the latest one ended; a long-lived
			// counter with a start in between overlaps both.
			name: "an earlier start after a later one, with a third counter between them",
			points: []source.Point{
				cumulative(1, s.Add(-2*time.Second), minute(30), 300),
				cumulative(1, s.Add(-time.Second), minute(1), 10), cumulative(1, s.Add(-time.Second), minute(40), 20),
				cumulative(1, s, minute(5), 100), cumulative(1, s, minute(10), 150),
			},
			input: 300 + 20 + 150, warned: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, c, ws := convert(t, tt.points)
			if c.PointsCounted != len(tt.points) || c.DuplicatePoints != 0 {
				t.Errorf("counting = %+v, want every point counted", c)
			}
			if len(got) != 1 || got[0].tokens.Input != tt.input {
				t.Errorf("records = %+v, want input %d", got, tt.input)
			}
			if tt.warned {
				warningWith(t, ws, phrase)
			} else {
				noWarningWith(t, ws, phrase)
			}
		})
	}
}

func TestMetricUsageDayBooking(t *testing.T) {
	midnight := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		at   time.Time
		day  string
	}{
		{"exactly at midnight belongs to the day that ended", midnight, "2026-11-10"},
		{"one nanosecond after midnight belongs to the new day", midnight.Add(time.Nanosecond), "2026-11-11"},
		{"one nanosecond before midnight", midnight.Add(-time.Nanosecond), "2026-11-10"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, _ := convert(t, []source.Point{delta(tt.at, 100)})
			if len(got) != 1 || got[0].day != tt.day {
				t.Errorf("records = %+v, want one on %s", got, tt.day)
			}
		})
	}
}

func TestMetricUsageEarlyStartWarning(t *testing.T) {
	const phrase = "started before the first day they were observed"
	previousDay := minute(-24 * 60)
	ofKind := func(p source.Point, k source.Kind) source.Point { p.Kind, p.Series[1] = k, byte(k); return p }
	tests := []struct {
		name           string
		points         []source.Point
		series, tokens int64 // 0 series: no warning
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
			series: 3, tokens: 1200,
		},
		{
			name:   "zero start",
			points: []source.Point{cumulative(1, time.Time{}, minute(0), 100)},
			series: 1, tokens: 100,
		},
		{
			name: "restart by a lower value inside a counter does not trigger it",
			points: []source.Point{
				cumulative(1, minute(-1), minute(0), 100), cumulative(1, minute(-1), minute(1), 50),
			},
		},
		{
			name: "restart with a new start on the same day does not trigger it",
			points: []source.Point{
				cumulative(1, minute(-1), minute(0), 100), cumulative(1, minute(1), minute(2), 50),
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
		{
			name: "first point at midnight is booked on the start day",
			points: []source.Point{cumulative(1,
				time.Date(2026, 11, 9, 23, 0, 0, 0, time.UTC), time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), 100)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, ws := convert(t, tt.points)
			if tt.series == 0 {
				noWarningWith(t, ws, phrase)
				return
			}
			if w := warningWith(t, ws, phrase); !hasNumber(w, tt.series) || !hasNumber(w, tt.tokens) {
				t.Errorf("warning %q does not name %d series and %d tokens", w, tt.series, tt.tokens)
			}
		})
	}
}

func TestMetricUsageScopeWarning(t *testing.T) {
	const phrase = "instrumentation scopes"
	inScope := func(p source.Point, scope string, series byte) source.Point {
		p.Scope, p.Series = scope, [16]byte{series}
		return p
	}
	tests := []struct {
		name   string
		second func(source.Point) source.Point // changes the second point, which is in another scope
		warned bool
	}{
		{"same model and kind", func(p source.Point) source.Point { return p }, true},
		{"another provider", func(p source.Point) source.Point { p.Provider = "other"; return p }, false},
		{"another model", func(p source.Point) source.Point { p.ResponseModel = "gpt-other"; return p }, false},
		{"another kind", func(p source.Point) source.Point { p.Kind = source.KindOutput; return p }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			points := []source.Point{inScope(delta(minute(0), 100), "sdk", 1), tt.second(inScope(delta(minute(0), 100), "framework", 2))}
			_, c, ws := convert(t, points)
			if c.PointsCounted != 2 {
				t.Errorf("PointsCounted = %d, want both points counted", c.PointsCounted)
			}
			if tt.warned {
				warningWith(t, ws, phrase)
			} else {
				noWarningWith(t, ws, phrase)
			}
		})
	}
	t.Run("one scope", func(t *testing.T) {
		_, _, ws := convert(t, []source.Point{inScope(delta(minute(0), 100), "sdk", 1), inScope(delta(minute(0), 50), "sdk", 2)})
		noWarningWith(t, ws, phrase)
	})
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
			_, err := metricUsage(tt.points, noSkip, &Counting{}, newWarnings(), &Result{})
			if err == nil || !strings.Contains(err.Error(), "not a representable token count") {
				t.Fatalf("err = %v, want unrepresentable count error", err)
			}
		})
	}
}

func TestMetricUsageIsDeterministic(t *testing.T) {
	// Five services with three series each; within a series, pairs of delta points share
	// start and time and differ in value, so the sort's tie-break decides the order.
	var points []source.Point
	for r := 0; r < 5; r++ {
		res := source.Resource{ServiceName: string(rune('a' + r))}
		for s := 0; s < 3; s++ {
			for k := 0; k < 4; k++ {
				at := minute((k / 2) * 61 * (s + 1))
				p := point(0, at.Add(-time.Minute), at, 0.1*float64(k)+float64(r)+1.0/3, false)
				p.Resource, p.Emitter, p.Series = res, emitter(res), hash16("series", res, s)
				points = append(points, p)
			}
		}
	}
	first, c, _ := convert(t, points)
	if c.PointsCounted != len(points) || c.DuplicatePoints != 0 {
		t.Fatalf("counting = %+v, want all %d points counted", c, len(points))
	}
	if !slices.IsSortedFunc(first, func(a, b record) int {
		return cmp.Or(strings.Compare(a.res.ServiceName, b.res.ServiceName), strings.Compare(a.day, b.day), bytes.Compare(a.emitter[:], b.emitter[:]))
	}) {
		t.Errorf("records are not sorted by service and day: %+v", first)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for n := 0; n < 20; n++ {
		shuffled := slices.Clone(points)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if again, _, _ := convert(t, shuffled); !slices.Equal(first, again) {
			t.Fatalf("records differ with input order:\n%+v\n%+v", first, again)
		}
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

func TestRunMetricsBillableSplitPerEmitter(t *testing.T) {
	from := func(p source.Point, e byte) source.Point {
		p.Emitter, p.Series = [16]byte{e}, hash16(p.Series, e)
		return p
	}
	res := run(t, withPoints(&source.Batch{},
		from(metricPoint(svcB, source.KindInput, 100), 1), from(metricPoint(svcB, source.KindCacheRead, 900), 1),
		from(metricPoint(svcB, source.KindInput, 1000), 2), from(metricPoint(svcB, source.KindCacheRead, 900), 2),
	), Options{})
	want := map[pricing.TokenType]int64{pricing.Input: 100 + 100, pricing.CacheRead: 1800}
	if got := tokensByType(res.Rows); !reflect.DeepEqual(got, want) {
		t.Errorf("tokens = %v, want %v", got, want)
	}
	if res.Counting.ExclusiveTotals != 1 {
		t.Errorf("ExclusiveTotals = %d, want 1", res.Counting.ExclusiveTotals)
	}
}

func TestRunCrossCheck(t *testing.T) {
	// Metric points arrive an hour after the spans: if the check leaked into the result,
	// the window would grow.
	ignored := func(res source.Resource, kind source.Kind, value float64) source.Point {
		p := metricPoint(res, kind, value)
		p.Time = day1.Add(time.Hour)
		return p
	}
	inModel := func(p source.Point, provider, model string) source.Point {
		p.Provider, p.ResponseModel, p.Series = provider, model, hash16(p.Series, provider, model)
		return p
	}
	spanFor := func(provider, request, response string, in int64) source.Span {
		s := span(1, 0, "chat", in, 0)
		s.Provider, s.RequestModel, s.ResponseModel = provider, request, response
		return s
	}
	// gatewaySpan is svcB's span 3 under hop 2, naming no provider.
	gatewaySpan := func(model string, in int64) source.Span {
		s := of(span(3, 2, "chat", in, 0), svcB)
		s.Provider, s.ResponseModel = "", model
		return s
	}
	spansAnd := func(points ...source.Point) *source.Batch {
		return withPoints(batch(span(1, 0, "chat", 1000, 100)), points...)
	}
	svcProd := source.Resource{ServiceName: "a", K8sNamespace: "ns-a", Environment: "prod"}
	gateway := func(points ...source.Point) *source.Batch {
		return withPoints(withHops(batch(span(1, 0, "chat", 1000, 100), of(span(3, 2, "chat", 1000, 100), svcB)), hop(2, 1)), points...)
	}

	// Spans from prod and staging, metrics from prod only: staging spans are not held
	// against prod metrics.
	staging := svcProd
	staging.Environment = "staging"
	twoDeployments := func(prodInput float64) *source.Batch {
		return withPoints(batch(of(span(1, 0, "chat", 1000, 100), svcProd), of(span(2, 0, "chat", 5000, 500), staging)),
			ignored(svcProd, source.KindInput, prodInput), ignored(svcProd, source.KindOutput, 100))
	}
	// manyDays has one metric record per day for 20 days, value tokens each.
	manyDays := func(value float64) *source.Batch {
		b := batch(span(1, 0, "chat", 1000, 100))
		for d := 0; d < 20; d++ {
			p := ignored(svcA, source.KindInput, value)
			p.Time, p.Start, p.Series = p.Time.Add(time.Duration(d)*24*time.Hour), p.Start.Add(time.Duration(d)*24*time.Hour), hash16(p.Series, d)
			b = withPoints(b, p)
		}
		return b
	}

	const mismatch, untraced = "spans report", "but no span does"
	tests := []struct {
		name      string
		countFrom CountFrom
		batch     *source.Batch
		numbers   []int64 // numbers the mismatch warning names; nil for no mismatch warning
		mentions  string  // text the mismatch warning must also contain
		untraced  string  // provider/model list named by the untraced-model warning; "" for none
		tokens    int64   // its token count
	}{
		{name: "spans of another deployment are not compared with these metrics", batch: twoDeployments(1000)},
		{name: "a mismatch names only the deployment the metrics describe", batch: twoDeployments(3000), numbers: []int64{1000, 100, 3000, 100}},
		{
			name: "several untraced models are one warning with their sum, by base name, sorted",
			batch: withPoints(batch(spanFor("acme", "", "cheap", 1_000_000)),
				inModel(ignored(svcA, source.KindInput, 1_000_000), "acme", "cheap"),
				inModel(ignored(svcA, source.KindInput, 10_000), "acme", "m2-20250101"),
				inModel(ignored(svcA, source.KindInput, 40_000), "acme", "m1")),
			untraced: "acme/m1, acme/m2 but", tokens: 50_000,
		},
		{name: "sums that do not fit int64 do not wrap", batch: manyDays(1e18), numbers: []int64{1000, 100}, mentions: "report 20000000000000000000 / 0"},
		{name: "large sums", batch: manyDays(1e15), numbers: []int64{1000, 100, 20_000_000_000_000_000}},
		{name: "equal totals", batch: spansAnd(ignored(svcA, source.KindInput, 1000), ignored(svcA, source.KindOutput, 100))},
		{
			name:    "metrics twice the spans",
			batch:   spansAnd(ignored(svcA, source.KindInput, 2000), ignored(svcA, source.KindOutput, 200)),
			numbers: []int64{1000, 100, 2000, 200},
		},
		{name: "within 5 percent", batch: spansAnd(ignored(svcA, source.KindInput, 1040), ignored(svcA, source.KindOutput, 96))},
		{
			name:    "only output differs",
			batch:   spansAnd(ignored(svcA, source.KindInput, 1000), ignored(svcA, source.KindOutput, 300)),
			numbers: []int64{1000, 100, 1000, 300},
		},
		{name: "output is not compared when metrics report only input", batch: spansAnd(ignored(svcA, source.KindInput, 1000))},
		{
			name:    "compared across differing resource attributes",
			batch:   withPoints(batch(of(span(1, 0, "chat", 1000, 100), svcProd)), ignored(source.Resource{ServiceName: "a"}, source.KindInput, 2000)),
			numbers: []int64{1000, 100, 2000, 0},
		},
		{
			name: "count-from spans checks too", countFrom: CountSpans,
			batch:   spansAnd(ignored(svcA, source.KindInput, 2000), ignored(svcA, source.KindOutput, 200)),
			numbers: []int64{1000, 100, 2000, 200},
		},
		{name: "count-from metrics never checks", countFrom: CountMetrics, batch: spansAnd(ignored(svcA, source.KindInput, 2000), ignored(svcA, source.KindOutput, 200))},
		{name: "a metrics-only service is never checked", batch: spansAnd(ignored(svcB, source.KindInput, 5000))},
		{
			name: "a model in the metrics but in no span",
			batch: withPoints(batch(spanFor("acme", "", "cheap", 1_000_000)),
				inModel(ignored(svcA, source.KindInput, 1_000_000), "acme", "cheap"), inModel(ignored(svcA, source.KindInput, 40_000), "acme", "m1")),
			untraced: "acme/m1 but", tokens: 40_000,
		},
		{
			name:  "a span's dated snapshot traces the undated model",
			batch: withPoints(batch(spanFor("openai", "", "gpt-x-2025-08-07", 1000)), inModel(ignored(svcA, source.KindInput, 1000), "openai", "gpt-x")),
		},
		{
			name:  "models are compared case-insensitively",
			batch: withPoints(batch(spanFor("openai", "GPT-X", "", 1000)), inModel(ignored(svcA, source.KindInput, 1000), "openai", "gpt-x")),
		},
		{
			// OpenLLMetry 0.47.5 names it "Anthropic" on spans and "anthropic" on metrics.
			name:  "providers are compared case-insensitively",
			batch: withPoints(batch(spanFor("Anthropic", "", "m1", 1000)), inModel(ignored(svcA, source.KindInput, 1000), "anthropic", "m1")),
		},
		{
			// LangChain's span and the SDK's span of one call, in separate traces.
			name: "one response in two traces of a service is compared once",
			batch: withPoints(batch(withResponse(span(1, 0, "chat", 1000, 100), "R"), inTrace(withResponse(span(2, 0, "chat", 1000, 100), "R"), 2)),
				ignored(svcA, source.KindInput, 1000), ignored(svcA, source.KindOutput, 100)),
		},
		{
			name:  "providers are compared case-insensitively the other way round",
			batch: withPoints(batch(spanFor("anthropic", "", "m1", 1000)), inModel(ignored(svcA, source.KindInput, 1000), "Anthropic", "m1")),
		},
		{
			// LangChain's copy lost the cache write; the SDK's has it. Either order.
			name: "of one response's two spans the larger is compared",
			batch: withPoints(batch(withResponse(span(1, 0, "chat", 1000, 100), "R"), inTrace(withResponse(withCacheRead(span(2, 0, "chat", 1000, 100), 800), "R"), 2)),
				ignored(svcA, source.KindInput, 200), ignored(svcA, source.KindOutput, 100)),
		},
		{
			name: "of one response's two spans the larger is compared, in reverse order",
			batch: withPoints(batch(inTrace(withResponse(withCacheRead(span(2, 0, "chat", 1000, 100), 800), "R"), 2), withResponse(span(1, 0, "chat", 1000, 100), "R")),
				ignored(svcA, source.KindInput, 200), ignored(svcA, source.KindOutput, 100)),
		},
		{
			name: "spans without a response ID are not merged",
			batch: withPoints(batch(span(1, 0, "chat", 1000, 100), inTrace(span(2, 0, "chat", 1000, 100), 2)),
				ignored(svcA, source.KindInput, 1000), ignored(svcA, source.KindOutput, 100)),
			numbers: []int64{2000, 200, 1000, 100},
		},
		{
			// Spans whose input includes the cached tokens, metrics whose input leaves them out.
			name:  "metric input without the cached tokens matches",
			batch: withPoints(batch(withCacheRead(span(1, 0, "chat", 1000, 100), 800)), ignored(svcA, source.KindInput, 200), ignored(svcA, source.KindOutput, 100)),
		},
		{
			// Anthropic's own convention: input leaves the cache reads out.
			name:  "exclusive span input matches metrics with the cached tokens",
			batch: withPoints(batch(withCacheRead(span(1, 0, "chat", 200, 100), 800)), ignored(svcA, source.KindInput, 1000), ignored(svcA, source.KindOutput, 100)),
		},
		{
			// 10% of a 90%-cached service's calls traced: span input with cache equals the
			// metrics' uncached input, but output still shows the gap.
			name: "a sampled cache-heavy service still warns",
			batch: withPoints(batch(withCacheRead(span(1, 0, "chat", 1000, 100), 900)),
				ignored(svcA, source.KindInput, 1000), ignored(svcA, source.KindOutput, 1000)),
			numbers:  []int64{1000, 100, 1000, 1000},
			mentions: "900 cached",
		},
		{
			// LiteLLM names no provider on its spans or its metrics.
			name: "a gateway's metrics without a provider are traced by its spans of the model",
			batch: withPoints(withHops(batch(spanFor("anthropic", "", "m1", 1000), gatewaySpan("m1", 1000)), hop(2, 1)),
				inModel(ignored(svcB, source.KindInput, 1000), "", "m1")),
		},
		{
			name:  "a span's request model also traces",
			batch: withPoints(batch(spanFor("openai", "alias", "real", 1000)), inModel(ignored(svcA, source.KindInput, 1000), "openai", "alias")),
		},
		{
			name:     "a model traced under another provider is untraced",
			batch:    withPoints(batch(spanFor("openai", "", "m1", 1000)), inModel(ignored(svcA, source.KindInput, 1000), "acme", "m1")),
			untraced: "acme/m1 but", tokens: 1000,
		},
		{name: "a downstream gateway's metrics match its own spans", batch: gateway(ignored(svcB, source.KindInput, 1000), ignored(svcB, source.KindOutput, 100))},
		{
			name:    "a downstream gateway's metrics are checked against its own spans",
			batch:   gateway(ignored(svcB, source.KindInput, 2000), ignored(svcB, source.KindOutput, 200)),
			numbers: []int64{1000, 100, 2000, 200},
		},
	}
	negative := regexp.MustCompile(`(^|\s)-\d`)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.batch, Options{CountFrom: tt.countFrom})
			if tt.numbers == nil {
				noWarningWith(t, res.Warnings, mismatch)
			} else {
				w := warningWith(t, res.Warnings, mismatch)
				if !strings.Contains(w, "its metrics report") || negative.MatchString(w) {
					t.Errorf("warning %q does not contain %q, or names a negative number", w, "its metrics report")
				}
				if !strings.Contains(w, tt.mentions) {
					t.Errorf("warning %q does not contain %q", w, tt.mentions)
				}
				for _, n := range tt.numbers {
					if !hasNumber(w, n) {
						t.Errorf("warning %q does not name %d", w, n)
					}
				}
			}
			if tt.untraced == "" {
				noWarningWith(t, res.Warnings, untraced)
			} else if w := warningWith(t, res.Warnings, untraced); !strings.Contains(w, tt.untraced) || !hasNumber(w, tt.tokens) {
				t.Errorf("warning %q does not name %s with %d tokens", w, tt.untraced, tt.tokens)
			}
		})
	}

	// The check reads the skipped points without counting them.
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

func TestRunCrossCheckIsDeterministic(t *testing.T) {
	// Float sums of these do not commute: 2^53 + 1 + 1 differs from 1 + 1 + 2^53.
	model := func(m string, value float64) source.Point {
		p := metricPoint(svcA, source.KindInput, value)
		p.Provider, p.ResponseModel, p.Series = "acme", m, hash16(p.Series, m)
		return p
	}
	b := withPoints(batch(span(1, 0, "chat", 1000, 100)), model("m1", 1<<53), model("m2", 1), model("m3", 1))
	first := run(t, b, Options{}).Warnings
	for n := 0; n < 50; n++ {
		if again := run(t, b, Options{}).Warnings; !slices.Equal(again, first) {
			t.Fatalf("warnings differ between runs:\n%q\n%q", first, again)
		}
	}
}

func TestSpansModeWarnsAboutServicesWithOnlyMetrics(t *testing.T) {
	const phrase = "so --count-from spans leaves them out"
	b := withPoints(batch(span(1, 0, "chat", 1000, 100)),
		metricPoint(svcA, source.KindInput, 1000), metricPoint(svcB, source.KindInput, 500), metricPoint(svcB, source.KindOutput, 70))

	w := warningWith(t, run(t, b, Options{CountFrom: CountSpans}).Warnings, phrase)
	if !strings.Contains(w, `"b"`) || !hasNumber(w, 570) {
		t.Errorf("warning %q does not name service b and its 570 tokens", w)
	}
	noWarningWith(t, run(t, b, Options{CountFrom: CountAuto}).Warnings, phrase)
	noWarningWith(t, run(t, b, Options{CountFrom: CountMetrics}).Warnings, phrase)

	// Another deployment of a service that does have spans is named as that deployment.
	prod, staging := source.Resource{ServiceName: "a", Environment: "prod"}, source.Resource{ServiceName: "a", Environment: "staging"}
	b = withPoints(batch(of(span(1, 0, "chat", 1000, 100), prod)), metricPoint(staging, source.KindInput, 500))
	if w := warningWith(t, run(t, b, Options{CountFrom: CountSpans}).Warnings, phrase); !strings.Contains(w, "environment=staging") {
		t.Errorf("warning %q does not name the staging deployment", w)
	}
}
