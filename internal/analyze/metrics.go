package analyze

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

// recordKey is one bucket of metric usage. The emitter is part of it so that each
// instrumentation's totals are split into billable types by its own convention.
type recordKey struct {
	emitter  [16]byte
	res      source.Resource
	provider string
	model    string
	day      string
}

// kindSums holds float token sums indexed by source.Kind.
type kindSums [source.KindReasoning + 1]float64

// metricUsage converts token metric points into reported totals per emitter, provider,
// model and UTC day. Points of resources for which skip returns true are not counted.
// See "Counting tokens once / Metrics" in ARCHITECTURE.md.
func metricUsage(points []source.Point, skip func(source.Resource) bool, c *Counting, warn *warnings, res *Result) ([]record, error) {
	selected := selectPoints(points, skip, c, warn)
	warnScopes(selected, warn)
	series := map[[16]byte][]source.Point{}
	for _, p := range selected {
		series[p.Series] = append(series[p.Series], p)
	}
	// Float addition is not associative: sum in a fixed order so results are reproducible.
	ids := slices.SortedFunc(maps.Keys(series), func(a, b [16]byte) int { return bytes.Compare(a[:], b[:]) })
	sums := map[recordKey]kindSums{}
	var odd oddities
	for _, id := range ids {
		for _, p := range contributions(series[id], c, res, &odd) {
			k := recordKey{emitter: p.Emitter, res: p.Resource, provider: p.Provider, model: model(p.ResponseModel, p.RequestModel), day: metricDay(p.Time)}
			s := sums[k]
			s[p.Kind] += p.Value
			sums[k] = s
		}
	}
	odd.warn(warn)
	return toRecords(sums)
}

// metricDay is the UTC day a point's tokens are booked on. A point reports usage up to
// its timestamp, so one stamped exactly at midnight belongs to the day that just ended.
func metricDay(t time.Time) string { return day(t.Add(-time.Nanosecond)) }

// familyKey is where one metric generation is preferred over the other: per resource and
// provider, and separately for embeddings and inference, which have different current
// metrics. Anything coarser would drop deprecated metrics that nothing else reports.
type familyKey struct {
	res        source.Resource
	provider   string
	embeddings bool
}

func familyOf(p source.Point) familyKey {
	return familyKey{p.Resource, p.Provider, p.Embeddings}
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
			current[familyOf(p)] = true
		}
		kept = append(kept, p)
	}
	selected := make([]source.Point, 0, len(kept))
	for _, p := range kept {
		if p.Family == source.FamilyLegacy && current[familyOf(p)] {
			c.PointsNotSelected++
			class, newer := "", "gen_ai.client.inference.usage.* metrics are"
			if p.Embeddings {
				class, newer = " for embeddings", "gen_ai.client.embeddings.operation.input_tokens is"
			}
			warn.add(fmt.Sprintf("service %q: deprecated %s ignored%s for provider %q because %s present",
				orUnknown(p.Resource.ServiceName), source.MetricTokenUsageLegacy, class, orUnknown(p.Provider), newer))
			continue
		}
		selected = append(selected, p)
	}
	return selected
}

// warnScopes warns when several instrumentation scopes of one service report the same
// kind of tokens for the same model. Unlike spans, metrics carry no parent links: if a
// framework and an SDK both instrument a call, both are counted, and only this warning
// and the span cross-check can tell.
func warnScopes(points []source.Point, warn *warnings) {
	type key struct {
		res             source.Resource
		provider, model string
		kind            source.Kind
		embeddings      bool
	}
	scopes := map[key]map[string]bool{}
	for _, p := range points {
		k := key{p.Resource, p.Provider, model(p.ResponseModel, p.RequestModel), p.Kind, p.Embeddings}
		if scopes[k] == nil {
			scopes[k] = map[string]bool{}
		}
		scopes[k][p.Scope] = true
	}
	for k, names := range scopes {
		if len(names) > 1 {
			warn.add(fmt.Sprintf("service %q: token metrics for %s/%s come from %d instrumentation scopes (%s); if they instrument the same calls, its metric totals are counted more than once",
				orUnknown(k.res.ServiceName), orUnknown(k.provider), orUnknown(k.model), len(names), list(slices.Sorted(maps.Keys(names)))))
		}
	}
}

// oddities tallies what the conversion of cumulative series had to assume.
type oddities struct {
	early       int     // streams whose first value may hold usage from earlier days
	earlyTokens float64 // their input and output: cache and reasoning are subsets of those
	decreases   int     // a counter went down without a new start time
}

func (o *oddities) warn(warn *warnings) {
	if o.early > 0 {
		warn.add(fmt.Sprintf("%d cumulative metric series started before the first day they were observed; their initial values (%.0f input and output tokens) are booked on that day and may include earlier usage",
			o.early, o.earlyTokens))
	}
	if o.decreases > 0 {
		warn.add(fmt.Sprintf("cumulative token counters decreased %d times without a new start time and were counted as restarts; if several processes report the same series (no service.instance.id or k8s.pod.name on the resource), metric totals are inflated",
			o.decreases))
	}
}

// contributions returns the counted points of one series, each with Value replaced by
// the tokens it adds. Delta values are taken as they are. A cumulative series is one
// counter per start time: after a restart, or when two processes cannot be told apart by
// their attributes, each start time is its own counter, differenced against its own
// previous value. A value that goes down is a restart; the full value is then new.
func contributions(pts []source.Point, c *Counting, res *Result, odd *oddities) []source.Point {
	sorted := slices.Clone(pts)
	slices.SortStableFunc(sorted, func(a, b source.Point) int {
		return cmp.Or(a.Start.Compare(b.Start), a.Time.Compare(b.Time), cmp.Compare(a.Value, b.Value))
	})
	out := make([]source.Point, 0, len(sorted))
	var prev source.Point
	for i, p := range sorted {
		sameCounter := i > 0 && p.Start.Equal(prev.Start)
		// A re-delivered point. Two delta points for the same interval with different
		// values come from different processes and both count.
		if sameCounter && p.Time.Equal(prev.Time) && (p.Cumulative || p.Value == prev.Value) {
			c.DuplicatePoints++
			continue
		}
		added := p.Value
		switch {
		case !p.Cumulative:
		case !sameCounter:
			odd.first(p)
		case p.Value >= prev.Value:
			added = p.Value - prev.Value
		default:
			odd.decreases++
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

// first notes the first value of a cumulative counter that started on an earlier day than
// it was first observed, or reports no start: part of it may be older usage. A zero Start
// is day 0001-01-01, so it counts as earlier.
func (o *oddities) first(p source.Point) {
	if p.Value == 0 || day(p.Start) >= metricDay(p.Time) {
		return
	}
	o.early++
	if p.Kind == source.KindInput || p.Kind == source.KindOutput {
		o.earlyTokens += p.Value
	}
}

// toRecords rounds the sums to whole tokens and returns them in a fixed order.
func toRecords(sums map[recordKey]kindSums) ([]record, error) {
	keys := slices.SortedFunc(maps.Keys(sums), func(a, b recordKey) int {
		return cmp.Or(
			cmp.Compare(a.res.ServiceName, b.res.ServiceName), cmp.Compare(a.res.ServiceNamespace, b.res.ServiceNamespace),
			cmp.Compare(a.res.K8sNamespace, b.res.K8sNamespace), cmp.Compare(a.res.Environment, b.res.Environment),
			cmp.Compare(a.provider, b.provider), cmp.Compare(a.model, b.model), cmp.Compare(a.day, b.day),
			bytes.Compare(a.emitter[:], b.emitter[:]),
		)
	})
	out := make([]record, 0, len(keys))
	for _, k := range keys {
		var n [source.KindReasoning + 1]int64
		for kind, f := range sums[k] {
			r := math.Round(f)
			if !(r >= 0 && r < math.MaxInt64) { // NaN fails both
				return nil, fmt.Errorf("analyze: metric token total %g for %q/%q on %s is not a representable token count",
					f, k.provider, k.model, k.day)
			}
			n[kind] = int64(r)
		}
		out = append(out, record{res: k.res, emitter: k.emitter, provider: k.provider, model: k.model, day: k.day, tokens: source.Tokens{
			Input: n[source.KindInput], Output: n[source.KindOutput], CacheRead: n[source.KindCacheRead],
			CacheWrite: n[source.KindCacheWrite], Reasoning: n[source.KindReasoning],
		}})
	}
	return out, nil
}

// crossCheckTolerance is how far two reports of the same usage may differ before a
// consistency check warns.
// ponytail: fixed 5% threshold; make it an option if real data needs another value.
const crossCheckTolerance = 0.05

// inOut is reported input and output totals: input with cached, output with reasoning.
type inOut struct{ in, out int64 }

// crossCheck compares, for services counted from spans, the spans with the service's
// metric points, which were not counted. Spans are often sampled while metrics are not,
// so span-derived cost can be silently low; metrics can also name models that no span of
// the service reports. Nothing counted is changed: the metrics are converted with
// throwaway counters, warnings and window.
func crossCheck(own []source.Span, points []source.Point, covered func(source.Resource) bool, warn *warnings) {
	metrics, err := metricUsage(points, func(r source.Resource) bool { return !covered(r) }, &Counting{}, newWarnings(), &Result{})
	if err != nil {
		warn.add(fmt.Sprintf("span/metric cross-check skipped: %v", err))
		return
	}
	// Only spans of the deployments the metrics describe are compared: prod spans must not
	// be held against prod-and-staging metrics, or the other way round.
	measured := map[string][]source.Resource{}
	for _, r := range metrics {
		if name := r.res.ServiceName; !slices.Contains(measured[name], r.res) {
			measured[name] = append(measured[name], r.res)
		}
	}
	type modelKey struct{ service, provider, model string }
	bySpans, traced := map[string]inOut{}, map[modelKey]bool{}
	for _, s := range own {
		if !slices.ContainsFunc(measured[s.Resource.ServiceName], func(m source.Resource) bool { return sameService(s.Resource, m) }) {
			continue
		}
		t := bySpans[s.Resource.ServiceName]
		bySpans[s.Resource.ServiceName] = inOut{t.in + s.Tokens.Input, t.out + s.Tokens.Output}
		for _, m := range []string{s.RequestModel, s.ResponseModel} {
			traced[modelKey{s.Resource.ServiceName, s.Provider, pricing.BaseModel(m)}] = true
		}
	}
	byMetrics, untraced := map[string]inOut{}, map[modelKey]int64{}
	for _, r := range metrics {
		name := r.res.ServiceName
		t := byMetrics[name]
		byMetrics[name] = inOut{t.in + r.tokens.Input, t.out + r.tokens.Output}
		if k := (modelKey{name, r.provider, pricing.BaseModel(r.model)}); !traced[k] {
			untraced[k] += r.tokens.Input + r.tokens.Output
		}
	}
	const advice = "spans may be sampled or not cover every call; compare with --count-from metrics"
	for name, m := range byMetrics {
		if s := bySpans[name]; differs(s.in, m.in) || differs(s.out, m.out) {
			warn.add(fmt.Sprintf("service %q: spans report %d input / %d output tokens but its metrics report %d / %d; %s",
				orUnknown(name), s.in, s.out, m.in, m.out, advice))
		}
	}
	for k, tokens := range untraced {
		if tokens > 0 {
			warn.add(fmt.Sprintf("service %q: its metrics report %d tokens for %s/%s but no span does, so they are not counted; %s",
				orUnknown(k.service), tokens, orUnknown(k.provider), orUnknown(k.model), advice))
		}
	}
}

// differs reports whether a span total and a metric total disagree. A kind the metrics
// do not report is not compared.
func differs(spans, metrics int64) bool {
	return metrics > 0 && math.Abs(float64(spans-metrics)) > crossCheckTolerance*float64(max(spans, metrics))
}
