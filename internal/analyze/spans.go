package analyze

import (
	"bytes"
	"sort"

	"github.com/alexremn/spendd/internal/source"
)

// nonInference lists gen_ai.operation.name values whose spans must not be counted: they
// either aggregate the usage of child inference spans (agents, workflows, runners) or are
// not inference at all. Unknown and missing operation names are treated as inference so
// that older instrumentation keeps working; the wrapper rule covers their parents.
var nonInference = map[string]bool{
	"invoke_agent":        true,
	"invoke_workflow":     true,
	"invoke_runner":       true,
	"create_agent":        true,
	"execute_tool":        true,
	"plan":                true,
	"retrieval":           true,
	"fetch_response":      true, // spec: SHOULD NOT report usage
	"user_speech":         true,
	"create_memory":       true,
	"create_memory_store": true,
	"delete_memory":       true,
	"delete_memory_store": true,
	"search_memory":       true,
	"update_memory":       true,
	"upsert_memory":       true,
}

type spanKey struct {
	trace [16]byte
	span  [8]byte
}

// selectSpans returns the spans whose tokens are counted, each exactly once, and records
// every exclusion in c. See "Counting tokens once" in ARCHITECTURE.md.
func selectSpans(b *source.Batch, c *Counting) []source.Span {
	// 1. Exact re-deliveries. Spans without an ID cannot be told apart, so they are kept.
	seen := make(map[spanKey]bool, len(b.Spans))
	var unique []source.Span
	for _, s := range b.Spans {
		if s.Span != ([8]byte{}) {
			k := spanKey{s.Trace, s.Span}
			if seen[k] {
				c.DuplicateSpans++
				continue
			}
			seen[k] = true
		}
		unique = append(unique, s)
	}
	c.UsageSpans = len(unique)

	// 2–3. Known aggregate or non-inference operations.
	candidates := make(map[spanKey]bool, len(unique))
	var inference []source.Span
	for _, s := range unique {
		if nonInference[s.Operation] {
			c.AggregateSpans++
			continue
		}
		inference = append(inference, s)
		candidates[spanKey{s.Trace, s.Span}] = true
	}

	// 4. Wrappers: a candidate with a candidate descendant repeats that descendant's usage.
	parent := make(map[spanKey][8]byte, len(b.Links))
	for _, l := range b.Links {
		k := spanKey{l.Trace, l.Span}
		if _, ok := parent[k]; !ok {
			parent[k] = l.Parent
		}
	}
	wrappers := map[spanKey]bool{}
	visited := map[spanKey]bool{} // ancestors already walked; also terminates cycles
	for _, s := range inference {
		for p := s.Parent; p != ([8]byte{}); {
			k := spanKey{s.Trace, p}
			if visited[k] {
				break
			}
			visited[k] = true
			// p != s.Span: a malformed span that is its own ancestor is not its own wrapper.
			if candidates[k] && p != s.Span {
				wrappers[k] = true
			}
			next, ok := parent[k]
			if !ok {
				break
			}
			p = next
		}
	}
	var leaves []source.Span
	for _, s := range inference {
		if s.Span != ([8]byte{}) && wrappers[spanKey{s.Trace, s.Span}] {
			c.WrapperSpans++
			continue
		}
		leaves = append(leaves, s)
	}

	// 5. One provider response is one billing event. Keep the earliest span that reports it.
	sort.SliceStable(leaves, func(i, j int) bool {
		a, b := leaves[i], leaves[j]
		if !a.End.Equal(b.End) {
			return a.End.Before(b.End)
		}
		if a.Trace != b.Trace {
			return bytes.Compare(a.Trace[:], b.Trace[:]) < 0
		}
		return bytes.Compare(a.Span[:], b.Span[:]) < 0
	})
	type responseKey struct{ provider, id string }
	responses := map[responseKey]bool{}
	var counted []source.Span
	for _, s := range leaves {
		if s.ResponseID != "" {
			k := responseKey{s.Provider, s.ResponseID}
			if responses[k] {
				c.DuplicateResponses++
				continue
			}
			responses[k] = true
		}
		counted = append(counted, s)
	}
	return counted
}
