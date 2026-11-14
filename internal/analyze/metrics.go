package analyze

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/alexremn/spendd/internal/source"
)

// usageKey is one output bucket of metric usage.
type usageKey struct {
	res      source.Resource
	provider string
	model    string
	day      string
}

// kindSums holds float token sums indexed by source.Kind.
type kindSums [source.KindReasoning + 1]float64

// metricUsage converts token metric points into reported totals per
// (resource, provider, model, UTC day). Points of resources for which skip returns true
// are not counted. See "Counting tokens once / Metrics" in ARCHITECTURE.md.
func metricUsage(points []source.Point, skip func(source.Resource) bool, c *Counting, warn *warnings, res *Result) ([]usage, error) {
	series := map[[16]byte][]source.Point{}
	for _, p := range selectPoints(points, skip, c, warn) {
		series[p.Series] = append(series[p.Series], p)
	}
	// Float addition is not associative: sum in a fixed order so results are reproducible.
	ids := slices.SortedFunc(maps.Keys(series), func(a, b [16]byte) int { return bytes.Compare(a[:], b[:]) })
	sums := map[usageKey]kindSums{}
	var early earlyStarts
	for _, id := range ids {
		pts := contributions(series[id], c, res)
		early.note(pts[0]) // a series always has a first point
		for _, p := range pts {
			k := usageKey{res: p.Resource, provider: p.Provider, model: model(p.ResponseModel, p.RequestModel), day: day(p.Time)}
			s := sums[k]
			s[p.Kind] += p.Value
			sums[k] = s
		}
	}
	if early.series > 0 {
		warn.add(fmt.Sprintf("%d cumulative metric series started before the first day they were observed; their initial values (%.0f input and output tokens) are booked on that day and may include earlier usage",
			early.series, early.tokens))
	}
	return toUsage(sums)
}

// earlyStarts tallies cumulative series whose first observed value may hold usage from
// days before it was observed: their history predates the input.
type earlyStarts struct {
	series int
	tokens float64 // input and output only: cache and reasoning are subsets of them
}

func (e *earlyStarts) note(first source.Point) {
	// A zero Start is day 0001-01-01, so it counts as earlier.
	if !first.Cumulative || first.Value == 0 || day(first.Start) >= day(first.Time) {
		return
	}
	e.series++
	if first.Kind == source.KindInput || first.Kind == source.KindOutput {
		e.tokens += first.Value
	}
}

// familyKey is where one metric family is preferred over the other: per resource, and
// separately for embeddings and inference, which have different current metrics.
type familyKey struct {
	res        source.Resource
	embeddings bool
}

// selectPoints drops the points of skipped resources and the deprecated metric family
// where the current one is present: both report the same tokens.
func selectPoints(points []source.Point, skip func(source.Resource) bool, c *Counting, warn *warnings) []source.Point {
	current := map[familyKey]bool{}
	var kept []source.Point
	for _, p := range points {
		if skip(p.Resource) {
			c.PointsNotSelected++
			continue
		}
		if p.Family == source.FamilyUsage {
			current[familyKey{p.Resource, p.Embeddings}] = true
		}
		kept = append(kept, p)
	}
	selected := make([]source.Point, 0, len(kept))
	for _, p := range kept {
		if p.Family == source.FamilyLegacy && current[familyKey{p.Resource, p.Embeddings}] {
			c.PointsNotSelected++
			class, newer := "", "gen_ai.client.inference.usage.* metrics are"
			if p.Embeddings {
				class, newer = " for embeddings", "gen_ai.client.embeddings.operation.input_tokens is"
			}
			warn.add(fmt.Sprintf("service %q: deprecated %s ignored%s because %s present",
				orUnknown(p.Resource.ServiceName), source.MetricTokenUsageLegacy, class, newer))
			continue
		}
		selected = append(selected, p)
	}
	return selected
}

// samplingTolerance is how far span and metric totals of one service may differ before
// the sampling cross-check warns.
// ponytail: fixed 5% threshold; make it an option if real data needs another value.
const samplingTolerance = 0.05

// checkSampling compares, for each resource counted from spans, the span totals with its
// metric points, which were not counted. Spans are often sampled while metrics are not,
// so span-derived cost can be silently low. Nothing counted is changed: the metrics are
// converted with throwaway counters, warnings and window.
func checkSampling(spans []source.Span, points []source.Point, fromSpans map[source.Resource]bool, warn *warnings) {
	metrics, err := metricUsage(points, func(r source.Resource) bool { return !fromSpans[r] }, &Counting{}, newWarnings(), &Result{})
	if err != nil {
		warn.add(fmt.Sprintf("sampling cross-check skipped: %v", err))
		return
	}
	type io struct{ in, out float64 } // reported totals: input incl. cached, output incl. reasoning
	byMetrics := map[source.Resource]io{}
	for _, u := range metrics {
		t := byMetrics[u.res]
		byMetrics[u.res] = io{t.in + float64(u.tokens.Input), t.out + float64(u.tokens.Output)}
	}
	bySpans := map[source.Resource]io{}
	for _, s := range spans {
		t := bySpans[s.Resource]
		bySpans[s.Resource] = io{t.in + float64(s.Tokens.Input), t.out + float64(s.Tokens.Output)}
	}
	for r, m := range byMetrics {
		s := bySpans[r]
		if differs(s.in, m.in) || differs(s.out, m.out) {
			warn.add(fmt.Sprintf("service %q: spans report %.0f input / %.0f output tokens but metrics report %.0f / %.0f; spans may be sampled or metrics double-emitted; compare with --count-from metrics",
				orUnknown(r.ServiceName), s.in, s.out, m.in, m.out))
		}
	}
}

// differs reports whether a span total and a metric total disagree. A kind the metrics
// do not report is not compared.
func differs(spans, metrics float64) bool {
	return metrics > 0 && math.Abs(spans-metrics) > samplingTolerance*math.Max(spans, metrics)
}

// contributions returns the counted points of one series in time order, each with Value
// replaced by the tokens it adds. Delta values are taken as they are. Cumulative values
// are differenced against the previous point; a new start time or a lower value is a
// counter reset, after which the full value is new.
func contributions(pts []source.Point, c *Counting, res *Result) []source.Point {
	sorted := slices.Clone(pts)
	// Stable, so the first delivery of a re-delivered point is the one kept.
	slices.SortStableFunc(sorted, func(a, b source.Point) int {
		return cmp.Or(a.Time.Compare(b.Time), a.Start.Compare(b.Start))
	})
	out := make([]source.Point, 0, len(sorted))
	var prev source.Point
	for i, p := range sorted {
		if i > 0 && p.Time.Equal(prev.Time) && p.Start.Equal(prev.Start) {
			c.DuplicatePoints++ // exporter retry
			continue
		}
		added := p.Value
		if p.Cumulative && i > 0 && p.Start.Equal(prev.Start) && p.Value >= prev.Value {
			added = p.Value - prev.Value
		}
		prev = p
		c.PointsCounted++
		if p.Deprecated {
			c.DeprecatedPoints++
		}
		res.observe(p.Time)
		p.Value = added
		out = append(out, p)
	}
	return out
}

// toUsage rounds the sums to whole tokens and returns them in a fixed order.
func toUsage(sums map[usageKey]kindSums) ([]usage, error) {
	keys := slices.SortedFunc(maps.Keys(sums), func(a, b usageKey) int {
		return cmp.Or(
			cmp.Compare(a.res.ServiceName, b.res.ServiceName), cmp.Compare(a.res.ServiceNamespace, b.res.ServiceNamespace),
			cmp.Compare(a.res.K8sNamespace, b.res.K8sNamespace), cmp.Compare(a.res.Environment, b.res.Environment),
			cmp.Compare(a.provider, b.provider), cmp.Compare(a.model, b.model), cmp.Compare(a.day, b.day),
		)
	})
	out := make([]usage, 0, len(keys))
	for _, k := range keys {
		var n [source.KindReasoning + 1]int64
		for kind, f := range sums[k] {
			r := math.Round(f)
			if !(r >= 0 && r < math.MaxInt64) { // NaN fails both
				return nil, fmt.Errorf("analyze: metric token total %g for %s/%s on %s is not a representable token count",
					f, orUnknown(k.provider), orUnknown(k.model), k.day)
			}
			n[kind] = int64(r)
		}
		out = append(out, usage{res: k.res, provider: k.provider, model: k.model, day: k.day, tokens: source.Tokens{
			Input: n[source.KindInput], Output: n[source.KindOutput], CacheRead: n[source.KindCacheRead],
			CacheWrite: n[source.KindCacheWrite], Reasoning: n[source.KindReasoning],
		}})
	}
	return out, nil
}
