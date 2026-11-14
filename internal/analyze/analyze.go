// Package analyze turns extracted telemetry into priced, attributed cost rows, counting
// every token exactly once.
package analyze

import (
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/alexremn/spendd/internal/attribution"
	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

// CountFrom selects the signal tokens are counted from.
type CountFrom string

const (
	CountAuto    CountFrom = "auto"    // per service: spans if it has any, else metrics
	CountSpans   CountFrom = "spans"   // spans only
	CountMetrics CountFrom = "metrics" // metrics only
)

// Signal names recorded on rows.
const (
	SignalSpans   = "spans"
	SignalMetrics = "metrics"
)

// Unknown stands in for a provider or model the telemetry did not name.
const Unknown = "(unknown)"

// Options configure a run. Prices is required; Teams may be nil.
type Options struct {
	CountFrom CountFrom
	Prices    *pricing.Table
	Teams     *attribution.Resolver
}

// Row is one cost bucket at full granularity.
type Row struct {
	Day              string // YYYY-MM-DD, UTC
	Team             string
	Service          string
	ServiceNamespace string
	K8sNamespace     string
	Environment      string
	Provider         string
	Model            string
	TokenType        pricing.TokenType
	Tokens           int64
	Cost             *big.Rat // nil when unpriced
	PriceRef         string   // price entry used, "" when unpriced
	Signal           string
}

// Counting explains what was counted and what was left out, and why.
type Counting struct {
	SpansSeen          int // all spans read, GenAI or not
	UsageSpans         int // distinct spans reporting tokens
	SpansCounted       int
	DuplicateSpans     int // same trace and span ID delivered again
	AggregateSpans     int // agent and workflow spans around counted calls, and fetch_response spans
	WrapperSpans       int // other spans around a counted call of their own service
	DownstreamSpans    int // spans below another service's usage span: counted at the caller
	DuplicateResponses int // another span already reported the same response ID
	SpansNotSelected   int // countable spans dropped because metrics were chosen
	InvalidSpans       int
	DeprecatedSpans    int // counted spans using deprecated attribute names

	PointsSeen        int // token metric data points read
	PointsCounted     int
	DuplicatePoints   int // same series, start and time (and, for deltas, value) delivered again
	PointsNotSelected int // points dropped: spans chosen, or a newer metric family present
	InvalidPoints     int
	DeprecatedPoints  int // counted points of the deprecated gen_ai.client.token.usage

	ExclusiveTotals  int // usage records whose totals were taken as excluding cached or reasoning tokens
	LogPayloads      int
	UnknownPayloads  int
	RejectedRequests int // otlp-http requests refused: capture full or body too large
}

// Result is the outcome of a run. Rows are sorted and deterministic.
type Result struct {
	Rows              []Row
	Counting          Counting
	Warnings          []string
	Start, End        time.Time // span of counted usage, zero when nothing was counted
	PriceTableVersion string
}

// record is reported token totals from one emitter for one bucket, before they are split
// into billable types. Per the spec input includes cached tokens and output includes
// reasoning tokens.
type record struct {
	res      source.Resource
	emitter  [16]byte
	provider string
	model    string
	day      string
	tokens   source.Tokens
}

type bucket struct {
	day      string
	res      source.Resource
	provider string
	model    string
	typ      pricing.TokenType
	signal   string
}

// Run counts, prices and attributes the usage in b.
func Run(b *source.Batch, opts Options) (*Result, error) {
	if opts.Prices == nil {
		return nil, fmt.Errorf("analyze: a price table is required")
	}
	switch opts.CountFrom {
	case "":
		opts.CountFrom = CountAuto
	case CountAuto, CountSpans, CountMetrics:
	default:
		return nil, fmt.Errorf("analyze: unknown count-from %q (want auto, spans or metrics)", opts.CountFrom)
	}

	res := &Result{PriceTableVersion: opts.Prices.Version}
	c := &res.Counting
	c.fromStats(b.Stats)
	warn := newWarnings()

	spanWarn := warn
	if opts.CountFrom == CountMetrics {
		spanWarn = newWarnings() // spans are not used: what is odd about them does not matter
	}
	sel := selectSpans(b, c, spanWarn)
	spans := sel.counted
	if opts.CountFrom == CountMetrics {
		c.SpansNotSelected, spans = len(spans), nil
	}
	covered := coveredBy(sel.services)
	skip := func(r source.Resource) bool {
		return opts.CountFrom == CountSpans || (opts.CountFrom == CountAuto && covered(r))
	}
	fromMetrics, err := metricUsage(b.Points, skip, c, warn, res)
	if err != nil {
		return nil, err
	}

	agg := map[bucket]int64{}
	exclusive := map[string]bool{} // services that reported exclusive totals, from either signal
	if err := add(agg, spanRecords(spans, c, res), SignalSpans, c, exclusive); err != nil {
		return nil, err
	}
	if err := add(agg, fromMetrics, SignalMetrics, c, exclusive); err != nil {
		return nil, err
	}
	if len(exclusive) > 0 {
		warn.add(fmt.Sprintf("totals that exclude cached or reasoning tokens were reported by %s; they were used as reported instead of being reduced by those tokens",
			list(slices.Sorted(maps.Keys(exclusive)))))
	}
	if opts.CountFrom == CountAuto {
		crossCheck(sel.own, b.Points, covered, warn)
	}
	if res.Rows, err = price(agg, opts, warn); err != nil {
		return nil, err
	}
	c.warn(warn)
	res.Warnings = warn.sorted()
	return res, nil
}

// fromStats copies what the source counted.
func (c *Counting) fromStats(s source.Stats) {
	c.SpansSeen = s.SpansSeen
	c.InvalidSpans = s.InvalidSpans
	c.PointsSeen = s.PointsSeen
	c.InvalidPoints = s.InvalidPoints
	c.LogPayloads = s.LogPayloads
	c.UnknownPayloads = s.UnknownPayloads
	c.RejectedRequests = s.RejectedRequests
}

// warn adds a warning for every counter that means input was left out.
func (c *Counting) warn(warn *warnings) {
	if c.InvalidSpans > 0 {
		warn.add(fmt.Sprintf("%d spans dropped: token count not a whole number between 0 and %d, no timestamp, or no span ID", c.InvalidSpans, int64(source.MaxSpanTokens)))
	}
	if c.InvalidPoints > 0 {
		warn.add(fmt.Sprintf("%d metric points dropped: unusable value, instrument type or temporality", c.InvalidPoints))
	}
	if c.UnknownPayloads > 0 {
		warn.add(fmt.Sprintf("%d JSON objects were not OTLP export requests and were skipped", c.UnknownPayloads))
	}
	if c.RejectedRequests > 0 {
		warn.add(fmt.Sprintf("INCOMPLETE: %d OTLP requests were refused (capture full or request too large); their usage is missing from this result", c.RejectedRequests))
	}
}

func (r *Result) observe(t time.Time) {
	if r.Start.IsZero() || t.Before(r.Start) {
		r.Start = t
	}
	if t.After(r.End) {
		r.End = t
	}
}

// spanRecords turns counted spans into records.
func spanRecords(spans []source.Span, c *Counting, res *Result) []record {
	recs := make([]record, 0, len(spans))
	for _, s := range spans {
		c.SpansCounted++
		if s.Deprecated {
			c.DeprecatedSpans++
		}
		res.observe(s.End)
		recs = append(recs, record{
			res: s.Resource, emitter: s.Emitter, provider: s.Provider,
			model: model(s.ResponseModel, s.RequestModel), day: day(s.End), tokens: s.Tokens,
		})
	}
	return recs
}

// sameService reports whether two resources describe one service. The name must match;
// the other attributes must not conflict. An attribute missing on one side is no
// conflict: trace and metric pipelines often enrich resources differently, and treating
// them as two services would count the same calls from both signals.
func sameService(a, b source.Resource) bool {
	agree := func(x, y string) bool { return x == y || x == "" || y == "" }
	return a.ServiceName == b.ServiceName && agree(a.ServiceNamespace, b.ServiceNamespace) &&
		agree(a.K8sNamespace, b.K8sNamespace) && agree(a.Environment, b.Environment)
}

// coveredBy returns a function reporting whether a resource is one of the services that
// report usage on spans, by sameService.
func coveredBy(services map[source.Resource]bool) func(source.Resource) bool {
	byName := map[string][]source.Resource{}
	for s := range services {
		byName[s.ServiceName] = append(byName[s.ServiceName], s)
	}
	memo := map[source.Resource]bool{}
	return func(r source.Resource) bool {
		covered, ok := memo[r]
		if !ok {
			covered = slices.ContainsFunc(byName[r.ServiceName], func(s source.Resource) bool { return sameService(s, r) })
			memo[r] = covered
		}
		return covered
	}
}

// convention says which subsets an emitter leaves out of the totals it reports.
type convention struct{ read, write, reasoning bool }

type conventionKey struct {
	emitter  [16]byte
	provider string
}

// conventions infers, per emitter and provider, whether reported totals include their
// subsets. The spec says input includes cached tokens and output includes reasoning
// tokens, but providers differ (Anthropic reports input without cache, Gemini output
// without thoughts) and so does instrumentation. A record whose subset is larger than its
// total proves that its emitter reports the subset separately; that then holds for all of
// the emitter's records, including those where the subset happens to fit.
func conventions(recs []record) map[conventionKey]convention {
	found := map[conventionKey]convention{}
	for _, r := range recs {
		k := conventionKey{r.emitter, r.provider}
		cv := found[k]
		cv.read = cv.read || r.tokens.CacheRead > r.tokens.Input
		cv.reasoning = cv.reasoning || r.tokens.Reasoning > r.tokens.Output
		if cv != (convention{}) {
			found[k] = cv
		}
	}
	// Cache writes are judged against what is left once reads are accounted for.
	for _, r := range recs {
		k := conventionKey{r.emitter, r.provider}
		cv := found[k]
		left := r.tokens.Input
		if !cv.read {
			left -= r.tokens.CacheRead
		}
		if r.tokens.CacheWrite > left {
			cv.write = true
			found[k] = cv
		}
	}
	return found
}

// add splits records into billable token types and adds them to agg. Services whose
// totals were taken as exclusive are added to exclusive.
func add(agg map[bucket]int64, recs []record, signal string, c *Counting, exclusive map[string]bool) error {
	found := conventions(recs)
	for _, r := range recs {
		t, cv := r.tokens, found[conventionKey{r.emitter, r.provider}]
		input, output := t.Input, t.Output
		// By construction of conventions none of these subtractions goes below zero.
		if !cv.read {
			input -= t.CacheRead
		}
		if !cv.write {
			input -= t.CacheWrite
		}
		if !cv.reasoning {
			output -= t.Reasoning
		}
		if (cv.read && t.CacheRead > 0) || (cv.write && t.CacheWrite > 0) || (cv.reasoning && t.Reasoning > 0) {
			c.ExclusiveTotals++
			exclusive[orUnknown(r.res.ServiceName)] = true
		}
		for i, n := range [...]int64{input, t.CacheRead, t.CacheWrite, output, t.Reasoning} {
			if n == 0 {
				continue
			}
			k := bucket{day: r.day, res: r.res, provider: r.provider, model: r.model, typ: pricing.TokenTypes[i], signal: signal}
			sum, overflow := addChecked(agg[k], n)
			if overflow {
				return fmt.Errorf("analyze: token count overflow for %q/%q", r.provider, r.model)
			}
			agg[k] = sum
		}
	}
	return nil
}

// list renders up to five names.
func list(names []string) string {
	const most = 5
	if len(names) > most {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
	}
	return strings.Join(names, ", ")
}

// price turns buckets into rows: team, price lookup and cost.
func price(agg map[bucket]int64, opts Options, warn *warnings) ([]Row, error) {
	type unpricedKey struct{ provider, model, reason string }
	unpriced := map[unpricedKey]int64{}
	teams := map[source.Resource]string{}

	rows := make([]Row, 0, len(agg))
	var total int64
	for k, tokens := range agg {
		// Every later sum of tokens is a part of this one, so none of them can overflow.
		var overflow bool
		if total, overflow = addChecked(total, tokens); overflow {
			return nil, fmt.Errorf("analyze: token count overflow: the input claims more than %d tokens in total", int64(math.MaxInt64))
		}
		team, ok := teams[k.res]
		if !ok {
			team = opts.Teams.Team(map[string]string{
				attribution.KeyServiceName:      k.res.ServiceName,
				attribution.KeyServiceNamespace: k.res.ServiceNamespace,
				attribution.KeyK8sNamespace:     k.res.K8sNamespace,
				attribution.KeyEnvironment:      k.res.Environment,
			})
			teams[k.res] = team
		}
		row := Row{
			Day: k.day, Team: team,
			Service: k.res.ServiceName, ServiceNamespace: k.res.ServiceNamespace,
			K8sNamespace: k.res.K8sNamespace, Environment: k.res.Environment,
			Provider: orUnknown(k.provider), Model: orUnknown(k.model),
			TokenType: k.typ, Tokens: tokens, Signal: k.signal,
		}

		d, _ := time.Parse(time.DateOnly, k.day)
		entry, found := opts.Prices.Lookup(k.provider, k.model, d)
		switch {
		case !found:
			unpriced[unpricedKey{row.Provider, row.Model, "no price entry"}] += tokens
		default:
			if rate, ok := entry.Rate(k.typ); ok {
				row.Cost = pricing.Cost(tokens, rate)
				row.PriceRef = entry.Ref()
				if !entry.IsFor(k.model) {
					warn.add(fmt.Sprintf("%s/%s is priced as %s: the table has no entry for this dated snapshot, and older snapshots can cost more", row.Provider, row.Model, entry.Ref()))
				}
			} else {
				unpriced[unpricedKey{row.Provider, row.Model, fmt.Sprintf("no %s rate in %s", k.typ, entry.Ref())}] += tokens
			}
		}
		rows = append(rows, row)
	}
	for k, n := range unpriced {
		warn.add(fmt.Sprintf("UNPRICED %s/%s: %d tokens have no cost (%s); add the model with --prices", k.provider, k.model, n, k.reason))
	}

	order := map[pricing.TokenType]int{}
	for i, t := range pricing.TokenTypes {
		order[t] = i
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		for _, cmp := range []int{
			compare(a.Day, b.Day), compare(a.Team, b.Team), compare(a.Service, b.Service),
			compare(a.ServiceNamespace, b.ServiceNamespace), compare(a.K8sNamespace, b.K8sNamespace),
			compare(a.Environment, b.Environment), compare(a.Provider, b.Provider),
			compare(a.Model, b.Model), order[a.TokenType] - order[b.TokenType], compare(a.Signal, b.Signal),
		} {
			if cmp != 0 {
				return cmp < 0
			}
		}
		return false
	})
	return rows, nil
}

func compare(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func addChecked(a, b int64) (sum int64, overflow bool) {
	if b > math.MaxInt64-a {
		return 0, true
	}
	return a + b, false
}

func model(response, request string) string {
	if response != "" {
		return response
	}
	return request
}

func day(t time.Time) string { return t.UTC().Format(time.DateOnly) }

func orUnknown(s string) string {
	if s == "" {
		return Unknown
	}
	return s
}

// warnings collects distinct messages and returns them sorted.
type warnings struct{ set map[string]bool }

func newWarnings() *warnings { return &warnings{set: map[string]bool{}} }

func (w *warnings) add(msg string) { w.set[msg] = true }

func (w *warnings) sorted() []string {
	out := make([]string, 0, len(w.set))
	for m := range w.set {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// Totals summarises a result.
type Totals struct {
	Tokens         int64
	Cost           *big.Rat // priced tokens only
	UnpricedTokens int64
	UnassignedCost *big.Rat // cost of rows no team claims
}

// Totals sums the rows.
func (r *Result) Totals() Totals {
	t := Totals{Cost: new(big.Rat), UnassignedCost: new(big.Rat)}
	for _, row := range r.Rows {
		t.Tokens += row.Tokens
		if row.Cost == nil {
			t.UnpricedTokens += row.Tokens
			continue
		}
		t.Cost.Add(t.Cost, row.Cost)
		if row.Team == attribution.Unassigned {
			t.UnassignedCost.Add(t.UnassignedCost, row.Cost)
		}
	}
	return t
}
