package analyze

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/alexremn/spendd/internal/source"
)

// aggregating lists operations whose spans sum up the usage of the calls beneath them.
// It only decides which counter an excluded span is reported under.
var aggregating = map[string]bool{
	"invoke_agent":    true,
	"invoke_workflow": true,
	"invoke_runner":   true,
	"create_agent":    true,
	"plan":            true,
}

// opFetchResponse retrieves an earlier response. It is not a billing event whatever it
// reports; the spec says it should not report usage at all.
const opFetchResponse = "fetch_response"

// maxChecked bounds the ancestor walks that only feed consistency checks, so that a
// hostile trace cannot make them quadratic. Real traces nest a handful of usage spans.
const maxChecked = 64

type spanKey struct {
	trace [16]byte
	span  [8]byte
}

// call is one billed model call: the innermost span that describes it, and the service
// it is attributed to.
type call struct {
	span source.Span     // provider, model, tokens, time: the record closest to the provider
	res  source.Resource // the outermost service that reports usage for it: who spent it
}

// selection is the outcome of span selection.
type selection struct {
	// counted holds every billed call exactly once.
	counted []call
	// own is each service's own complete view: its innermost usage spans, whether or not
	// a span of another service was counted for the same call. It is what the service's
	// metrics report.
	own []source.Span
	// usage is every distinct usage span, counted or not: evidence of how its emitter
	// reports totals.
	usage []source.Span
	// services are the resources that report usage on spans.
	services map[source.Resource]bool
}

// selectSpans decides which spans are counted. See "Counting tokens once" in
// ARCHITECTURE.md. Every exclusion is recorded in c.
//
// A call is often described by several spans: an agent span that sums its turns, a
// framework span around an SDK span, an application span around a gateway's. The
// innermost one is the call itself and the closest to the provider, so its provider,
// model, tokens and response ID are the ones counted; the spans around it repeat it.
// The cost is attributed to the outermost service that reports usage for the call: the
// caller spent the money, and a shared gateway must not absorb every team's cost.
func selectSpans(b *source.Batch, c *Counting, warn *warnings) selection {
	sel := selection{services: map[source.Resource]bool{}}
	for _, s := range uniqueSpans(b.Spans, c, warn) {
		if s.Operation == opFetchResponse {
			c.AggregateSpans++
			continue
		}
		sel.services[s.Resource] = true
		sel.usage = append(sel.usage, s)
	}
	above := usageAbove(b.Links, sel.usage)
	sel.usage = withCallerProviders(sel.usage, above)
	sel.own = ownView(sel.usage, above)
	spans := sel.usage

	around := make([]bool, len(spans)) // has a usage span beneath it
	for i := range spans {
		for j := above[i]; j >= 0 && !around[j]; j = above[j] {
			around[j] = true
		}
	}
	top := topmost(above)
	var leaves []call
	var leafAt []int
	for i, s := range spans {
		switch {
		case around[i] && aggregating[s.Operation]:
			c.AggregateSpans++
		case around[i]:
			c.WrapperSpans++
		default:
			leaf := call{span: s, res: spans[top[i]].Resource}
			if leaf.res != s.Resource {
				c.DownstreamSpans++
			}
			leaves = append(leaves, leaf)
			leafAt = append(leafAt, i)
		}
	}
	warnShortfall(spans, above, around, leafAt, conventions(evidence(spans)), warn)

	sel.counted = uniqueResponses(leaves, c)
	return sel
}

// withCallerProviders returns the spans with a provider filled in where a span names none
// (LiteLLM sends gen_ai.system as ""): the provider of the nearest usage span around it,
// through spans that repeat the same call. An agent's span sums several calls, so the walk
// stops there.
func withCallerProviders(spans []source.Span, above []int) []source.Span {
	filled := slices.Clone(spans)
	for i := range filled {
		if filled[i].Provider != "" {
			continue
		}
		for j, hops := above[i], 0; j >= 0 && hops < maxChecked && !aggregating[spans[j].Operation]; j, hops = above[j], hops+1 {
			if spans[j].Provider != "" {
				filled[i].Provider = spans[j].Provider
				break
			}
		}
	}
	return filled
}

// topmost returns, for each span, the index of the outermost usage span above it, or its
// own index when there is none.
func topmost(above []int) []int {
	top := make([]int, len(above))
	done := make([]bool, len(above))
	for start := range above {
		var path []int
		i := start
		for !done[i] && above[i] >= 0 {
			path = append(path, i)
			i = above[i]
		}
		root := i
		if done[i] {
			root = top[i]
		}
		top[i], done[i] = root, true
		for _, k := range path {
			top[k], done[k] = root, true
		}
	}
	return top
}

// uniqueSpans drops re-deliveries: the same trace and span ID again. Copies that disagree
// are reduced to one that does not depend on the order of the input: the one reporting
// the most tokens, so that a copy exported again with its usage filled in is not lost. A
// warning counts the spans whose copies disagree.
func uniqueSpans(spans []source.Span, c *Counting, warn *warnings) []source.Span {
	at := make(map[spanKey]int, len(spans))
	disagree := map[spanKey]bool{}
	unique := make([]source.Span, 0, len(spans))
	for _, s := range spans {
		k := spanKey{s.Trace, s.Span}
		i, seen := at[k]
		if !seen {
			at[k] = len(unique)
			unique = append(unique, s)
			continue
		}
		c.DuplicateSpans++
		if d := compareCopies(s, unique[i]); d != 0 {
			disagree[k] = true
			if d > 0 {
				unique[i] = s
			}
		}
	}
	if len(disagree) > 0 {
		warn.add(fmt.Sprintf("%d spans were re-delivered with different content (same trace and span ID); the copy reporting the most tokens was counted", len(disagree)))
	}
	c.UsageSpans = len(unique)
	return unique
}

// compareCopies orders two copies of one span: by total tokens first, then by every other
// field, so that the copy kept does not depend on which arrived first.
func compareCopies(a, b source.Span) int {
	total := func(t source.Tokens) int64 { return t.Input + t.Output + t.CacheRead + t.CacheWrite + t.Reasoning }
	flag := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	ta, tb := a.Tokens, b.Tokens
	return cmp.Or(
		cmp.Compare(total(ta), total(tb)), cmp.Compare(ta.Input, tb.Input), cmp.Compare(ta.Output, tb.Output),
		cmp.Compare(ta.CacheRead, tb.CacheRead), cmp.Compare(ta.CacheWrite, tb.CacheWrite), cmp.Compare(ta.CacheWrite1h, tb.CacheWrite1h),
		cmp.Compare(ta.Reasoning, tb.Reasoning),
		a.End.Compare(b.End), a.Start.Compare(b.Start), bytes.Compare(a.Parent[:], b.Parent[:]),
		compareResources(a.Resource, b.Resource), bytes.Compare(a.Emitter[:], b.Emitter[:]),
		cmp.Compare(a.Operation, b.Operation), cmp.Compare(a.Provider, b.Provider),
		cmp.Compare(a.RequestModel, b.RequestModel), cmp.Compare(a.ResponseModel, b.ResponseModel),
		cmp.Compare(a.ResponseID, b.ResponseID), cmp.Compare(flag(a.Deprecated), flag(b.Deprecated)),
	)
}

// usageAbove returns, for each usage span, the index of the nearest usage span among its
// ancestors, or -1. Parent links of all spans are followed, so spans without usage in
// between do not hide the relationship. The result is always a forest: links that would
// close a cycle are cut.
func usageAbove(links []source.Link, spans []source.Span) []int {
	parent := make(map[spanKey][8]byte, len(links))
	for _, l := range links {
		// A re-delivered span may name another parent: the larger ID is taken, whatever
		// the order of the input.
		k := spanKey{l.Trace, l.Span}
		if p, ok := parent[k]; !ok || bytes.Compare(l.Parent[:], p[:]) > 0 {
			parent[k] = l.Parent
		}
	}
	index := make(map[spanKey]int, len(spans))
	for i, s := range spans {
		index[spanKey{s.Trace, s.Span}] = i
	}

	const walking = -2        // on the path being walked: meeting it again is a cycle
	memo := map[spanKey]int{} // nearest usage span at or above a span without usage
	nearest := func(k spanKey) int {
		var path []spanKey
		found := -1
		for k.span != ([8]byte{}) {
			if i, ok := index[k]; ok {
				found = i
				break
			}
			if v, ok := memo[k]; ok {
				if v != walking { // walking: a cycle of spans without usage
					found = v
				}
				break
			}
			memo[k] = walking
			path = append(path, k)
			p, ok := parent[k]
			if !ok {
				break
			}
			k = spanKey{k.trace, p}
		}
		for _, k := range path {
			memo[k] = found
		}
		return found
	}

	above := make([]int, len(spans))
	for i, s := range spans {
		above[i] = nearest(spanKey{s.Trace, s.Parent})
		if above[i] == i {
			above[i] = -1 // a span cannot be above itself
		}
	}
	cutCycles(spans, above)
	return above
}

// cutCycles makes above a forest. Each span has at most one span above it, so a cycle is
// found by walking up; it is cut at the largest ID among its usage spans, so the result
// does not depend on the order of the input. Cycles only occur in malformed traces.
func cutCycles(spans []source.Span, above []int) {
	walk := make([]int, len(spans)) // number of the walk that first reached a span
	for start := range spans {
		if walk[start] != 0 {
			continue
		}
		n := start + 1
		for i := start; i >= 0 && walk[i] == 0; i = above[i] {
			walk[i] = n
			if j := above[i]; j >= 0 && walk[j] == n {
				cut := j
				for k := above[j]; k != j; k = above[k] {
					if compareSpans(spans[k], spans[cut]) > 0 {
						cut = k
					}
				}
				above[cut] = -1
				break
			}
		}
	}
}

// ownView returns the spans that have no usage span of their own service beneath them,
// one per response the service reports.
func ownView(spans []source.Span, above []int) []source.Span {
	around := make([]bool, len(spans))
	for i, s := range spans {
		for j, hops := above[i], 0; j >= 0 && hops < maxChecked; j, hops = above[j], hops+1 {
			if spans[j].Resource == s.Resource {
				around[j] = true
			}
		}
	}
	// One response reported twice by a service, such as by a framework and by the SDK in
	// separate traces, is one call to its metrics: the copy with the most tokens is kept.
	// The provider is not part of the key: the two instrumentations may name it differently.
	type responseKey struct {
		res source.Resource
		id  string
	}
	var own []source.Span
	at := map[responseKey]int{}
	for i, s := range spans {
		if around[i] {
			continue
		}
		if s.ResponseID == "" {
			own = append(own, s)
			continue
		}
		k := responseKey{s.Resource, s.ResponseID}
		if j, seen := at[k]; seen {
			if compareCopies(s, own[j]) > 0 {
				own[j] = s
			}
			continue
		}
		at[k] = len(own)
		own = append(own, s)
	}
	return own
}

// warnShortfall warns when excluded outer spans report more tokens than the calls counted
// beneath them: an inner call is then missing its usage or its span, or the outer span has
// usage of its own. Totals are compared in full — with the cached and reasoning tokens an
// emitter reports separately added back — so that an outer span following the spec and an
// inner one that does not are not mistaken for a gap.
func warnShortfall(spans []source.Span, above []int, around []bool, leafAt []int, found map[conventionKey]convention, warn *warnings) {
	gross := func(s source.Span) int64 {
		t, cv := s.Tokens, found[conventionKey{s.Emitter, s.Provider}]
		n := t.Input + t.Output
		if cv.read {
			n += t.CacheRead
		}
		if cv.write {
			n += t.CacheWrite
		}
		if cv.reasoning {
			n += t.Reasoning
		}
		return n
	}
	beneath := make([]int64, len(spans))
	for _, i := range leafAt {
		n := gross(spans[i])
		for j, hops := above[i], 0; j >= 0 && hops < maxChecked; j, hops = above[j], hops+1 {
			beneath[j] += n
		}
	}
	var short int
	var worst int64
	for i, s := range spans {
		reported := gross(s)
		if gap := reported - beneath[i]; around[i] && float64(gap) > crossCheckTolerance*float64(reported) {
			short++
			worst = max(worst, gap)
		}
	}
	if short > 0 {
		warn.add(fmt.Sprintf("%d agent or wrapper spans report more tokens than the calls counted beneath them (up to %d more on one span): an inner call is missing its usage, or the outer span has usage of its own. Only the inner calls were counted",
			short, worst))
	}
}

// uniqueResponses keeps one call per provider response: a response is one billing event,
// however many spans report it. The earliest to end is the closest to the provider and
// is kept. When trace context was lost between an application and its gateway, both
// report the response in separate traces: a duplicate from another service that encloses
// the kept span in time is its caller and is charged, the widest one if there are several.
// A caller known from the trace itself is never overridden.
func uniqueResponses(leaves []call, c *Counting) []call {
	sorted := slices.Clone(leaves)
	slices.SortStableFunc(sorted, func(a, b call) int {
		return cmp.Or(a.span.End.Compare(b.span.End), compareSpans(a.span, b.span))
	})
	type responseKey struct{ provider, id string }
	kept := map[responseKey]int{}
	enclosed := map[int]time.Time{} // start of the widest enclosing duplicate found so far
	counted := make([]call, 0, len(sorted))
	for _, l := range sorted {
		if l.span.ResponseID == "" {
			counted = append(counted, l)
			continue
		}
		k := responseKey{l.span.Provider, l.span.ResponseID}
		i, seen := kept[k]
		if !seen {
			kept[k] = len(counted)
			counted = append(counted, l)
			continue
		}
		c.DuplicateResponses++
		first := counted[i].span
		_, reattributed := enclosed[i]
		fromTrace := counted[i].res != first.Resource && !reattributed
		encloses := !l.span.Start.IsZero() && !first.Start.IsZero() && !l.span.Start.After(first.Start)
		if fromTrace || l.span.Resource == first.Resource || !encloses {
			continue
		}
		if widest, ok := enclosed[i]; !ok || l.span.Start.Before(widest) {
			enclosed[i] = l.span.Start
			counted[i].res = l.res
		}
	}
	return counted
}

func compareSpans(a, b source.Span) int {
	return cmp.Or(bytes.Compare(a.Trace[:], b.Trace[:]), bytes.Compare(a.Span[:], b.Span[:]))
}
