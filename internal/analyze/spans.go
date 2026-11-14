package analyze

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"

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

// selection is the outcome of span selection.
type selection struct {
	// counted holds every billed call exactly once.
	counted []source.Span
	// own is each service's own complete view: its innermost usage spans, whether or not
	// another service's span was counted for them. It is what the service's metrics report.
	own []source.Span
	// services are the resources that report usage on spans at all.
	services map[source.Resource]bool
}

// selectSpans decides which spans are counted. See "Counting tokens once" in
// ARCHITECTURE.md. Every exclusion is recorded in c.
//
// A call is often described by several spans: an agent span that sums its turns, a
// framework span around an SDK span, an application span around a gateway's. Within one
// service the innermost span is the call itself, so it is counted and the spans around it
// are not. Across services the outermost wins: the caller is the one that spent the
// money, and a gateway must not absorb every team's cost.
func selectSpans(b *source.Batch, c *Counting, warn *warnings) selection {
	sel := selection{services: map[source.Resource]bool{}}
	var spans []source.Span
	for _, s := range uniqueSpans(b.Spans, c) {
		sel.services[s.Resource] = true
		if s.Operation == opFetchResponse {
			c.AggregateSpans++
			continue
		}
		spans = append(spans, s)
	}
	above := usageAbove(b.Links, spans)

	downstream := foreignAbove(spans, above)
	around := make([]bool, len(spans)) // has a counted span of its own service beneath it
	for i := range spans {
		if downstream[i] {
			c.DownstreamSpans++
			continue
		}
		// Every usage span above one that is not downstream belongs to the same service.
		for j := above[i]; j >= 0 && !around[j]; j = above[j] {
			around[j] = true
		}
	}

	var leaves []source.Span
	var leafAt []int
	for i, s := range spans {
		switch {
		case downstream[i]:
		case around[i] && aggregating[s.Operation]:
			c.AggregateSpans++
		case around[i]:
			c.WrapperSpans++
		default:
			leaves = append(leaves, s)
			leafAt = append(leafAt, i)
		}
	}
	warnShortfall(spans, above, around, leafAt, warn)

	sel.own = ownView(spans, above)
	sel.counted = uniqueResponses(leaves, c)
	return sel
}

// uniqueSpans drops exact re-deliveries: the same trace and span ID again.
func uniqueSpans(spans []source.Span, c *Counting) []source.Span {
	seen := make(map[spanKey]bool, len(spans))
	unique := make([]source.Span, 0, len(spans))
	for _, s := range spans {
		k := spanKey{s.Trace, s.Span}
		if seen[k] {
			c.DuplicateSpans++
			continue
		}
		seen[k] = true
		unique = append(unique, s)
	}
	c.UsageSpans = len(unique)
	return unique
}

// usageAbove returns, for each usage span, the index of the nearest usage span among its
// ancestors, or -1. Parent links of all spans are followed, so spans without usage in
// between do not hide the relationship. The result is always a forest: links that would
// close a cycle are cut.
func usageAbove(links []source.Link, spans []source.Span) []int {
	parent := make(map[spanKey][8]byte, len(links))
	for _, l := range links {
		k := spanKey{l.Trace, l.Span}
		if _, ok := parent[k]; !ok {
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

// foreignAbove reports, per span, whether a usage span of another service is among its
// ancestors: that service made the call, and is the one counted for it.
func foreignAbove(spans []source.Span, above []int) []bool {
	const unknown, no, yes = 0, 1, 2
	state := make([]uint8, len(spans))
	for start := range spans {
		var path []int
		i := start
		for i >= 0 && state[i] == unknown {
			path = append(path, i)
			i = above[i]
		}
		// Resolve from the top of the walked path down: each span depends on the one above.
		for n := len(path) - 1; n >= 0; n-- {
			k, up := path[n], above[path[n]]
			state[k] = no
			if up >= 0 && (spans[up].Resource != spans[k].Resource || state[up] == yes) {
				state[k] = yes
			}
		}
	}
	foreign := make([]bool, len(spans))
	for i, s := range state {
		foreign[i] = s == yes
	}
	return foreign
}

// ownView returns the spans that have no usage span of their own service beneath them.
func ownView(spans []source.Span, above []int) []source.Span {
	around := make([]bool, len(spans))
	for i, s := range spans {
		for j, hops := above[i], 0; j >= 0 && hops < maxChecked; j, hops = above[j], hops+1 {
			if spans[j].Resource == s.Resource {
				around[j] = true
			}
		}
	}
	var own []source.Span
	for i, s := range spans {
		if !around[i] {
			own = append(own, s)
		}
	}
	return own
}

// warnShortfall warns when excluded outer spans report more tokens than the calls counted
// beneath them: an inner call is then missing its usage, or its span.
func warnShortfall(spans []source.Span, above []int, around []bool, leafAt []int, warn *warnings) {
	beneath := make([]int64, len(spans))
	for _, i := range leafAt {
		n := spans[i].Tokens.Input + spans[i].Tokens.Output
		for j, hops := above[i], 0; j >= 0 && hops < maxChecked; j, hops = above[j], hops+1 {
			beneath[j] += n
		}
	}
	var short int
	var worst int64
	for i, s := range spans {
		reported := s.Tokens.Input + s.Tokens.Output
		if gap := reported - beneath[i]; around[i] && float64(gap) > crossCheckTolerance*float64(reported) {
			short++
			worst = max(worst, gap)
		}
	}
	if short > 0 {
		warn.add(fmt.Sprintf("%d agent or wrapper spans report more tokens than the calls counted beneath them (up to %d more on one span); an inner call may be missing its usage. The inner calls were counted",
			short, worst))
	}
}

// uniqueResponses keeps one span per provider response: a response is one billing event,
// however many spans report it. The earliest span wins.
func uniqueResponses(leaves []source.Span, c *Counting) []source.Span {
	sorted := slices.Clone(leaves)
	slices.SortStableFunc(sorted, func(a, b source.Span) int {
		return cmp.Or(a.End.Compare(b.End), compareSpans(a, b))
	})
	type responseKey struct{ provider, id string }
	seen := map[responseKey]bool{}
	counted := make([]source.Span, 0, len(sorted))
	for _, s := range sorted {
		if s.ResponseID != "" {
			k := responseKey{s.Provider, s.ResponseID}
			if seen[k] {
				c.DuplicateResponses++
				continue
			}
			seen[k] = true
		}
		counted = append(counted, s)
	}
	return counted
}

func compareSpans(a, b source.Span) int {
	return cmp.Or(bytes.Compare(a.Trace[:], b.Trace[:]), bytes.Compare(a.Span[:], b.Span[:]))
}
