package analyze

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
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
			k := recordKey{emitter: p.Emitter, res: p.Resource, provider: p.Provider, model: model(p.ResponseModel, p.RequestModel), day: usageDay(p.Time)}
			s := sums[k]
			s[p.Kind] += p.Value
			sums[k] = s
		}
	}
	odd.warn(warn)
	return toRecords(sums)
}

// usageDay is the UTC day usage is booked on. A point reports usage up to its timestamp
// and a span's call ends at its end time, so either one exactly at midnight belongs to the
// day that just ended.
func usageDay(t time.Time) string { return day(t.Add(-time.Nanosecond)) }

// familyKey is where one metric generation is preferred over the other: per resource,
// provider and kind of tokens, and separately for embeddings and inference, which have
// different current metrics. Anything coarser would drop deprecated metrics that nothing
// else reports: current cache-read points alone must not hide deprecated input and output.
type familyKey struct {
	res        source.Resource
	provider   string
	kind       source.Kind
	embeddings bool
}

func familyOf(p source.Point) familyKey {
	return familyKey{p.Resource, p.Provider, p.Kind, p.Embeddings}
}

// selectPoints drops the points of skipped resources and the deprecated metric family
// where the current one reports the same kind of tokens: both report the same tokens.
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
	backwards   int     // a counter with an earlier start time appeared after a later one ended
	duplicates  int     // points dropped as re-deliveries
	sameInstant int     // a counter reported another value at the same instant
	changed     int     // a counter's number of values changed from one instant to the next
	noStart     int     // cumulative counters that report no start time
}

func (o *oddities) warn(warn *warnings) {
	if o.duplicates > 0 {
		warn.add(fmt.Sprintf("%d metric points were dropped as re-deliveries (same series, start, time and value); if several processes report the same series, these were their own usage and metric totals are undercounted: add a resource attribute that tells them apart, such as service.instance.id",
			o.duplicates))
	}
	if o.sameInstant > 0 {
		warn.add(fmt.Sprintf("cumulative token counters reported different values at the same instant %d times: several processes share a series and were told apart by the order of their values, which is exact only while the same processes report at every instant; add a resource attribute that tells them apart, such as service.instance.id",
			o.sameInstant))
	}
	if o.changed > 0 {
		warn.add(fmt.Sprintf("for cumulative token counters shared by several processes, the number of values changed %d times from one instant to the next (a process missed an export, stopped or started); metric totals are inflated, by up to a whole counter value each time; add a resource attribute that tells them apart, such as service.instance.id",
			o.changed))
	}
	if o.noStart > 0 {
		warn.add(fmt.Sprintf("%d cumulative token counters report no start time, so a restart is only noticed when the value goes down; usage of a restarted process that climbs past the previous value is undercounted. Report start times, and a resource attribute such as service.instance.id",
			o.noStart))
	}
	if o.early > 0 {
		warn.add(fmt.Sprintf("%d cumulative metric series started before the first day they were observed; their initial values (%.0f input and output tokens) are booked on that day and may include earlier usage",
			o.early, o.earlyTokens))
	}
	if o.decreases > 0 {
		warn.add(fmt.Sprintf("cumulative token counters decreased %d times without a new start time and were counted as restarts; if several processes report the same series (no service.instance.id or k8s.pod.name on the resource), metric totals are inflated",
			o.decreases))
	}
	if o.backwards > 0 {
		warn.add(fmt.Sprintf("cumulative token counters reported an earlier start time after a later one %d times; each start time was counted as its own counter, which counts tokens twice if it is one process whose start time moved",
			o.backwards))
	}
}

// contributions returns the counted points of one series, each with Value replaced by
// the tokens it adds. Delta values are taken as they are. A cumulative series is one
// counter per start time: after a restart, or when two processes cannot be told apart by
// their attributes, each start time is its own counter, differenced against its own
// previous value. A value that goes down is a restart; the full value is then new.
// Several values at one instant are several processes sharing the counter: each is
// differenced against the value of the same rank at the previous instant, and one beyond
// those is new in full.
func contributions(pts []source.Point, c *Counting, res *Result, odd *oddities) []source.Point {
	sorted := slices.Clone(pts)
	slices.SortStableFunc(sorted, func(a, b source.Point) int {
		return cmp.Or(a.Start.Compare(b.Start), a.Time.Compare(b.Time), cmp.Compare(a.Value, b.Value))
	})
	out := make([]source.Point, 0, len(sorted))
	var prev source.Point
	var last, now []float64 // the counter's values at its previous instant and at this one, ascending
	var seen [][2]time.Time // first and last observation of each cumulative counter, in start order
	for i, p := range sorted {
		sameCounter := i > 0 && p.Start.Equal(prev.Start)
		sameInstant := sameCounter && p.Time.Equal(prev.Time)
		// The same observation again is a re-delivery. The same instant with another value
		// is another process that cannot be told apart, and counts.
		if sameInstant && p.Value == prev.Value {
			c.DuplicatePoints++
			odd.duplicates++
			continue
		}
		if p.Cumulative && !sameInstant && len(last) > 0 && len(now) != len(last) {
			odd.changed++ // the instant just finished, against the one before it
		}
		switch {
		case !sameCounter:
			last, now = nil, nil
		case !sameInstant:
			last, now = now, nil
		}
		rank := len(now)
		now = append(now, p.Value)
		added := p.Value
		switch {
		case !p.Cumulative:
		case rank >= len(last): // the first value of a counter, or of another process
			odd.first(p)
			if rank == 0 {
				if p.Start.IsZero() {
					odd.noStart++
				}
				seen = append(seen, [2]time.Time{p.Time, p.Time})
			}
		case p.Value >= last[rank]:
			added = p.Value - last[rank]
		default:
			odd.decreases++
		}
		if p.Cumulative && rank > 0 {
			odd.sameInstant++
		}
		if p.Cumulative {
			seen[len(seen)-1][1] = p.Time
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
	if prev.Cumulative && len(last) > 0 && len(now) != len(last) {
		odd.changed++ // the last instant
	}
	// A restart begins a counter with a later start time, observed later. One with an
	// earlier start time that is first observed after a later one has ended is not that.
	// Any earlier start counts, not only the previous one: a long-lived counter in between
	// must not hide it.
	var latestFirst time.Time // latest first observation among the earlier starts
	for i, s := range seen {
		if i > 0 && latestFirst.After(s[1]) {
			odd.backwards++
		}
		if s[0].After(latestFirst) {
			latestFirst = s[0]
		}
	}
	return out
}

// first notes the first value of a cumulative counter that started on an earlier day than
// it was first observed, or reports no start: part of it may be older usage. A zero Start
// is day 0001-01-01, so it counts as earlier.
func (o *oddities) first(p source.Point) {
	if p.Value == 0 || day(p.Start) >= usageDay(p.Time) {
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
		out = append(out, record{res: k.res, origin: k.res.ServiceName, emitter: k.emitter, provider: k.provider, model: k.model, day: k.day, tokens: source.Tokens{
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

// inOut is reported input and output totals: input with cached, output with reasoning,
// and for spans also input without cached and output without reasoning, since metrics of
// the same instrumentation may leave them out. Floats, because these sums are only
// compared and must not wrap.
type inOut struct{ in, out, inFresh, outFresh float64 }

func (t inOut) plus(tokens source.Tokens) inOut {
	return inOut{in: t.in + float64(tokens.Input), out: t.out + float64(tokens.Output)}
}

// plusBillable adds a span's billable split, in pricing.TokenTypes order.
func (t inOut) plusBillable(b [6]int64) inOut {
	return inOut{
		in: t.in + float64(b[0]+b[1]+b[2]+b[3]), out: t.out + float64(b[4]+b[5]),
		inFresh: t.inFresh + float64(b[0]), outFresh: t.outFresh + float64(b[4]),
	}
}

// crossCheck compares, for services counted from spans, the spans with the service's
// metric points, which were not counted. Spans are often sampled while metrics are not,
// so span-derived cost can be silently low; metrics can also name models that no span of
// the service reports. Nothing counted is changed: the metrics are converted with
// throwaway counters, warnings and window.
//
// Spans are split by the conventions found for counting (own is a subset of the spans they
// were inferred from, so no split goes below zero), and a metric total passes when it
// matches the span total with or without cached input, or reasoning output, since metrics
// may leave those out where spans include them. A sampled service still shows: its output
// differs whatever its cache share.
func crossCheck(own []source.Span, points []source.Point, covered func(source.Resource) bool, found map[conventionKey]convention, warn *warnings) {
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
		name := s.Resource.ServiceName
		if !slices.ContainsFunc(measured[name], func(m source.Resource) bool { return sameService(s.Resource, m) }) {
			continue
		}
		bySpans[name] = bySpans[name].plusBillable(billable(s.Tokens, found[conventionKey{s.Emitter, s.Provider}]))
		for _, m := range []string{s.RequestModel, s.ResponseModel} {
			// Metrics without a provider (LiteLLM's) are traced by any span of the model.
			traced[modelKey{name, strings.ToLower(s.Provider), pricing.BaseModel(m)}] = true
			traced[modelKey{name, "", pricing.BaseModel(m)}] = true
		}
	}
	byMetrics := map[string]inOut{}
	untraced := map[string]map[string]float64{} // service -> provider/model -> tokens
	for _, r := range metrics {
		name := r.res.ServiceName
		byMetrics[name] = byMetrics[name].plus(r.tokens)
		tokens := float64(r.tokens.Input) + float64(r.tokens.Output)
		if base := pricing.BaseModel(r.model); !traced[modelKey{name, strings.ToLower(r.provider), base}] && tokens > 0 {
			if untraced[name] == nil {
				untraced[name] = map[string]float64{}
			}
			untraced[name][orUnknown(r.provider)+"/"+orUnknown(base)] += tokens
		}
	}
	const advice = "spans may be sampled or not cover every call; compare with --count-from metrics"
	for name, m := range byMetrics {
		s := bySpans[name]
		if (differs(s.in, m.in) && differs(s.inFresh, m.in)) || (differs(s.out, m.out) && differs(s.outFresh, m.out)) {
			warn.add(fmt.Sprintf("service %q: spans report %.0f input (%.0f cached) / %.0f output tokens but its metrics report %.0f / %.0f; %s",
				orUnknown(name), s.in, s.in-s.inFresh, s.out, m.in, m.out, advice))
		}
	}
	for name, models := range untraced {
		names := slices.Sorted(maps.Keys(models))
		var total float64
		for _, m := range names { // in a fixed order: float sums depend on it
			total += models[m]
		}
		warn.add(fmt.Sprintf("service %q: its metrics report %.0f tokens for %s but no span does, so they are not counted; %s",
			orUnknown(name), total, list(names), advice))
	}
}

// warnOnlyMetrics names the deployments that --count-from spans leaves out altogether: they
// report tokens in metrics and none on spans.
func warnOnlyMetrics(points []source.Point, covered func(source.Resource) bool, warn *warnings) {
	left, err := metricUsage(points, covered, &Counting{}, newWarnings(), &Result{})
	if err != nil {
		warn.add(fmt.Sprintf("services with only metrics could not be totalled: %v", err))
		return
	}
	tokens := map[source.Resource]float64{}
	for _, r := range left {
		tokens[r.res] += float64(r.tokens.Input) + float64(r.tokens.Output)
	}
	for res, n := range tokens {
		if n > 0 {
			warn.add(fmt.Sprintf("service %q (%s): its metrics report %.0f tokens and none of its spans do, so --count-from spans leaves them out; unless another service's spans describe the same calls, count them with --count-from auto",
				orUnknown(res.ServiceName), describe(res), n))
		}
	}
}

// differs reports whether a span total and a metric total disagree. A kind the metrics
// do not report is not compared.
func differs(spans, metrics float64) bool {
	return metrics > 0 && math.Abs(spans-metrics) > crossCheckTolerance*max(spans, metrics)
}
