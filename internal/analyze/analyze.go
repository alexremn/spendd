// Package analyze turns extracted telemetry into priced, attributed cost rows, counting
// every token exactly once.
package analyze

import (
	"cmp"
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
	Teams     *attribution.Rules
}

// Row is one cost bucket at full granularity.
type Row struct {
	Day              string // YYYY-MM-DD, UTC
	Team             string
	Unassigned       bool // no rule assigned a team: Team is the teams file's default, or attribution.Unassigned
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
	WrapperSpans       int // other spans around a counted call: frameworks, callers of a gateway
	DownstreamSpans    int // counted spans made for another service's usage span, and charged to it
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

	ExclusiveTotals   int // usage records whose totals were taken as excluding cached or reasoning tokens
	LogPayloads       int
	UnknownPayloads   int
	RejectedRequests  int // otlp-http requests refused or abandoned that may have held usage
	TruncatedRequests int // requests cut off at the end of a file, skipped
	EmptyFiles        int // input files without an OTLP export request, skipped
}

// Result is the outcome of a run. Rows are sorted and deterministic.
type Result struct {
	Rows              []Row
	Counting          Counting
	Warnings          []string
	Start, End        time.Time // span of counted usage, zero when nothing was counted
	PriceTableVersion string
	CostCheck         CostCheck
}

// record is reported token totals from one emitter for one bucket, before they are split
// into billable types. Per the spec input includes cached tokens and output includes
// reasoning tokens.
type record struct {
	res      source.Resource // who it is charged to
	origin   string          // service.name of whoever reported it
	emitter  [16]byte
	provider string
	model    string
	day      string
	tokens   source.Tokens
	cost     string // cost the span reported for the call, "" when none
	sum      bool   // an agent's or workflow's span: its tokens may be several calls'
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

	// With metrics forced, spans are not used: how they would have been selected and what
	// is odd about them does not belong in the result.
	spanCount, spanWarn := c, warn
	if opts.CountFrom == CountMetrics {
		spanCount, spanWarn = &Counting{}, newWarnings()
	}
	sel := selectSpans(b, spanCount, spanWarn)
	calls := sel.counted
	if opts.CountFrom == CountMetrics {
		c.UsageSpans, c.SpansNotSelected, calls = spanCount.UsageSpans, len(calls), nil
	}
	covered := coveredBy(sel.services)
	skip := func(r source.Resource) bool {
		return opts.CountFrom == CountSpans || (opts.CountFrom == CountAuto && covered.has(r))
	}
	fromMetrics, err := metricUsage(b.Points, skip, c, warn, res)
	if err != nil {
		return nil, err
	}
	fromSpans := spanRecords(calls, c, res)

	// Every usage span is evidence of how its emitter reports totals, counted or not, and
	// so are the metric records: one instrumentation follows one convention.
	found := conventions(slices.Concat(evidence(sel.usage), fromMetrics))
	agg := map[bucket]int64{}
	exclusive := map[string]bool{} // services whose totals were taken as exclusive
	if err := add(agg, fromSpans, SignalSpans, found, c, exclusive); err != nil {
		return nil, err
	}
	if err := add(agg, fromMetrics, SignalMetrics, found, c, exclusive); err != nil {
		return nil, err
	}
	res.CostCheck = checkCosts(fromSpans, found, opts.Prices, warn)
	warnLongPrompts(fromSpans, found, opts.Prices, warn)
	if len(exclusive) > 0 {
		warn.add(fmt.Sprintf("totals that exclude cached or reasoning tokens were reported by %s; they were used as reported instead of being reduced by those tokens",
			list(slices.Sorted(maps.Keys(exclusive)))))
	}
	if opts.CountFrom != CountMetrics {
		crossCheck(sel.own, b.Points, covered.has, found, warn)
	}
	if opts.CountFrom == CountSpans {
		warnOnlyMetrics(b.Points, covered.has, warn)
	}
	covered.warn(warn) // last: it reports the matches made above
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
	c.TruncatedRequests = s.TruncatedRequests
	c.EmptyFiles = s.EmptyFiles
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
		warn.add(fmt.Sprintf("INCOMPLETE: %d OTLP requests were refused (capture full, too large, unsupported, malformed or unreadable); their usage may be missing from this result", c.RejectedRequests))
	}
	if c.TruncatedRequests > 0 {
		warn.add(fmt.Sprintf("INCOMPLETE: %d OTLP requests cut off at the end of a file were skipped (the file was still being written or was rotated mid-write); their usage is missing from this result", c.TruncatedRequests))
	}
	if c.EmptyFiles > 0 {
		warn.add(fmt.Sprintf("%d input files held no OTLP export requests and were skipped", c.EmptyFiles))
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

// spanRecords turns counted calls into records: the span's data, attributed to the
// service the call was made for.
func spanRecords(calls []call, c *Counting, res *Result) []record {
	recs := make([]record, 0, len(calls))
	for _, k := range calls {
		s := k.span
		c.SpansCounted++
		if s.Deprecated {
			c.DeprecatedSpans++
		}
		res.observe(s.End)
		recs = append(recs, record{
			res: k.res, origin: s.Resource.ServiceName, emitter: s.Emitter, provider: s.Provider,
			model: model(s.ResponseModel, s.RequestModel), day: usageDay(s.End), tokens: s.Tokens,
			cost: s.ReportedCost, sum: aggregating[s.Operation],
		})
	}
	return recs
}

// evidence turns usage spans into records for conventions only.
func evidence(spans []source.Span) []record {
	recs := make([]record, 0, len(spans))
	for _, s := range spans {
		recs = append(recs, record{emitter: s.Emitter, provider: s.Provider, tokens: s.Tokens})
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

// coverage answers whether a metric resource is one of the services that report usage on
// spans, by sameService, and remembers the answers that rest on a missing attribute.
type coverage struct {
	byName  map[string][]source.Resource
	memo    map[source.Resource]bool
	lenient map[source.Resource]source.Resource // metric resource -> span resource it was matched to
}

func coveredBy(services map[source.Resource]bool) *coverage {
	cv := &coverage{byName: map[string][]source.Resource{}, memo: map[source.Resource]bool{}, lenient: map[source.Resource]source.Resource{}}
	for s := range services {
		cv.byName[s.ServiceName] = append(cv.byName[s.ServiceName], s)
	}
	for _, rs := range cv.byName {
		slices.SortFunc(rs, compareResources) // the match reported must not depend on map order
	}
	return cv
}

func (cv *coverage) has(r source.Resource) bool {
	covered, ok := cv.memo[r]
	if ok {
		return covered
	}
	candidates := cv.byName[r.ServiceName]
	if slices.Contains(candidates, r) {
		covered = true
	} else if i := slices.IndexFunc(candidates, func(s source.Resource) bool { return sameService(s, r) }); i >= 0 {
		covered = true
		cv.lenient[r] = candidates[i]
	}
	cv.memo[r] = covered
	return covered
}

// warn names every match that rests on an attribute one signal does not carry. It is the
// right call when the two pipelines label one service differently, and a silent loss when
// they are two deployments, so it is always said.
func (cv *coverage) warn(warn *warnings) {
	for m, s := range cv.lenient {
		warn.add(fmt.Sprintf("service %q: its metrics (%s) were taken to describe the same service as its spans (%s) and were not counted; if they are different deployments, label both signals alike",
			orUnknown(m.ServiceName), describe(m), describe(s)))
	}
}

// describe renders the attributes that tell deployments of a service apart.
func describe(r source.Resource) string {
	var parts []string
	for _, kv := range [][2]string{{"service.namespace", r.ServiceNamespace}, {"k8s.namespace.name", r.K8sNamespace}, {"environment", r.Environment}} {
		if kv[1] != "" {
			parts = append(parts, kv[0]+"="+kv[1])
		}
	}
	if len(parts) == 0 {
		return "no namespace or environment"
	}
	return strings.Join(parts, ", ")
}

func compareResources(a, b source.Resource) int {
	return cmp.Or(compare(a.ServiceName, b.ServiceName), compare(a.ServiceNamespace, b.ServiceNamespace),
		compare(a.K8sNamespace, b.K8sNamespace), compare(a.Environment, b.Environment))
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
		// An emitter that reports cache reads next to its input does the same for writes.
		cv.write = cv.write || cv.read
		if cv != (convention{}) {
			found[k] = cv
		}
	}
	// Otherwise cache writes are judged against what is left once reads are subtracted.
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

// add splits records into billable token types by the conventions found and adds them to
// agg. Services whose totals were taken as exclusive are added to exclusive.
func add(agg map[bucket]int64, recs []record, signal string, found map[conventionKey]convention, c *Counting, exclusive map[string]bool) error {
	for _, r := range recs {
		t, cv := r.tokens, found[conventionKey{r.emitter, r.provider}]
		if (cv.read && t.CacheRead > 0) || (cv.write && t.CacheWrite > 0) || (cv.reasoning && t.Reasoning > 0) {
			c.ExclusiveTotals++
			exclusive[orUnknown(r.origin)] = true
		}
		for i, n := range billable(t, cv) {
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

// billable splits reported totals into billable token counts, in pricing.TokenTypes order.
// None goes below zero when cv was inferred from a superset of the records split.
func billable(t source.Tokens, cv convention) [6]int64 {
	input, output := t.Input, t.Output
	if !cv.read {
		input -= t.CacheRead
	}
	if !cv.write {
		input -= t.CacheWrite
	}
	if !cv.reasoning {
		output -= t.Reasoning
	}
	// The 1-hour writes are part of the cache writes; a larger count is capped to them.
	writes1h := min(t.CacheWrite1h, t.CacheWrite)
	return [...]int64{input, t.CacheRead, t.CacheWrite - writes1h, writes1h, output, t.Reasoning}
}

// list renders up to five names.
func list(names []string) string {
	const most = 5
	if len(names) > most {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
	}
	return strings.Join(names, ", ")
}

// attr looks up a resource attribute by its OTel name; "" means the resource lacks it.
func attr(r source.Resource) func(key string) string {
	return func(key string) string {
		switch key {
		case attribution.KeyServiceName:
			return r.ServiceName
		case attribution.KeyServiceNamespace:
			return r.ServiceNamespace
		case attribution.KeyK8sNamespace:
			return r.K8sNamespace
		case attribution.KeyEnvironment:
			return r.Environment
		}
		return ""
	}
}

// price turns buckets into rows: team, price lookup and cost.
func price(agg map[bucket]int64, opts Options, warn *warnings) ([]Row, error) {
	type unpricedKey struct{ provider, model, reason string }
	unpriced := map[unpricedKey]int64{}
	type owner struct {
		team       string
		unassigned bool
	}
	teams := map[source.Resource]owner{}
	for _, key := range opts.Teams.Keys() {
		if !slices.Contains(attribution.ResourceKeys, key) {
			warn.add(fmt.Sprintf("teams file: rules match on %q, which is not a resource attribute spendd reads (%s); those rules never match",
				key, strings.Join(attribution.ResourceKeys, ", ")))
		}
	}

	rows := make([]Row, 0, len(agg))
	var total int64
	for k, tokens := range agg {
		// Every later sum of tokens is a part of this one, so none of them can overflow.
		var overflow bool
		if total, overflow = addChecked(total, tokens); overflow {
			return nil, fmt.Errorf("analyze: token count overflow: the input claims more than %d tokens in total", int64(math.MaxInt64))
		}
		o, ok := teams[k.res]
		if !ok {
			team, assigned := opts.Teams.Team(attr(k.res))
			o = owner{team, !assigned}
			teams[k.res] = o
		}
		row := Row{
			Day: k.day, Team: o.team, Unassigned: o.unassigned,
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
		for _, d := range []int{
			compare(a.Day, b.Day), compare(a.Team, b.Team), compare(a.Service, b.Service),
			compare(a.ServiceNamespace, b.ServiceNamespace), compare(a.K8sNamespace, b.K8sNamespace),
			compare(a.Environment, b.Environment), compare(a.Provider, b.Provider),
			compare(a.Model, b.Model), order[a.TokenType] - order[b.TokenType], compare(a.Signal, b.Signal),
		} {
			if d != 0 {
				return d < 0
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
	UnassignedCost *big.Rat // cost of the rows flagged Unassigned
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
		if row.Unassigned {
			t.UnassignedCost.Add(t.UnassignedCost, row.Cost)
		}
	}
	return t
}
