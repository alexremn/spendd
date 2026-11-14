// Package analyze turns extracted telemetry into priced, attributed cost rows, counting
// every token exactly once.
package analyze

import (
	"fmt"
	"math"
	"math/big"
	"sort"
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
	AggregateSpans     int // agent, workflow, tool and other non-inference spans
	WrapperSpans       int // spans with a usage-reporting descendant
	DuplicateResponses int // another span already reported the same response ID
	SpansNotSelected   int // countable spans dropped because metrics were chosen
	InvalidSpans       int
	DeprecatedSpans    int // counted spans using deprecated attribute names

	PointsSeen        int // token metric data points read
	PointsCounted     int
	DuplicatePoints   int // same series, start and time delivered again
	PointsNotSelected int // points dropped: spans chosen, or a newer metric family present
	InvalidPoints     int
	DeprecatedPoints  int // counted points of the deprecated gen_ai.client.token.usage

	ExclusiveTotals int // usage where cached/reasoning tokens exceeded the total they belong to
	LogPayloads     int
	UnknownPayloads int
}

// Result is the outcome of a run. Rows are sorted and deterministic.
type Result struct {
	Rows              []Row
	Counting          Counting
	Warnings          []string
	Start, End        time.Time // span of counted usage, zero when nothing was counted
	PriceTableVersion string
}

// usage is reported token totals for one bucket before splitting into billable types.
type usage struct {
	res      source.Resource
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
	c.SpansSeen = b.Stats.SpansSeen
	c.InvalidSpans = b.Stats.InvalidSpans
	c.PointsSeen = b.Stats.PointsSeen
	c.InvalidPoints = b.Stats.InvalidPoints
	c.LogPayloads = b.Stats.LogPayloads
	c.UnknownPayloads = b.Stats.UnknownPayloads

	agg := map[bucket]int64{}
	warn := newWarnings()

	spans := selectSpans(b, c)
	if opts.CountFrom == CountMetrics {
		c.SpansNotSelected = len(spans)
		spans = nil
	}
	spanServices := map[source.Resource]bool{}
	for _, s := range spans {
		spanServices[s.Resource] = true
		c.SpansCounted++
		if s.Deprecated {
			c.DeprecatedSpans++
		}
		res.observe(s.End)
		u := usage{res: s.Resource, provider: s.Provider, model: model(s.ResponseModel, s.RequestModel), day: day(s.End), tokens: s.Tokens}
		if err := add(agg, u, SignalSpans, c); err != nil {
			return nil, err
		}
	}

	skip := func(r source.Resource) bool {
		return opts.CountFrom == CountSpans || (opts.CountFrom == CountAuto && spanServices[r])
	}
	totals, err := metricUsage(b.Points, skip, c, warn, res)
	if err != nil {
		return nil, err
	}
	for _, u := range totals {
		if err := add(agg, u, SignalMetrics, c); err != nil {
			return nil, err
		}
	}
	if opts.CountFrom == CountAuto {
		checkSampling(spans, b.Points, spanServices, warn)
	}

	res.Rows = price(agg, opts, warn)
	if c.ExclusiveTotals > 0 {
		warn.add(fmt.Sprintf("%d usage records reported cached or reasoning tokens above the total they should be part of; totals were used as-is (instrumentation reports exclusive counts)", c.ExclusiveTotals))
	}
	if c.InvalidSpans > 0 {
		warn.add(fmt.Sprintf("%d spans dropped: token count not a non-negative whole number, or no timestamp", c.InvalidSpans))
	}
	if c.InvalidPoints > 0 {
		warn.add(fmt.Sprintf("%d metric points dropped: unusable value, instrument type or temporality", c.InvalidPoints))
	}
	if c.UnknownPayloads > 0 {
		warn.add(fmt.Sprintf("%d JSON objects were not OTLP export requests and were skipped", c.UnknownPayloads))
	}
	res.Warnings = warn.sorted()
	return res, nil
}

func (r *Result) observe(t time.Time) {
	if r.Start.IsZero() || t.Before(r.Start) {
		r.Start = t
	}
	if t.After(r.End) {
		r.End = t
	}
}

// add splits reported totals into billable token types and adds them to agg.
func add(agg map[bucket]int64, u usage, signal string, c *Counting) error {
	t := u.tokens
	input, output := t.Input, t.Output
	cached, overflow := addChecked(t.CacheRead, t.CacheWrite)
	if overflow {
		return fmt.Errorf("analyze: token count overflow for %s/%s", u.provider, u.model)
	}
	// Per the spec the totals include these subsets. When they do not fit, the
	// instrumentation reported exclusive totals: keep the total as it is.
	if cached > input {
		c.ExclusiveTotals++
	} else {
		input -= cached
	}
	if t.Reasoning > output {
		c.ExclusiveTotals++
	} else {
		output -= t.Reasoning
	}

	for typ, n := range map[pricing.TokenType]int64{
		pricing.Input: input, pricing.CacheRead: t.CacheRead, pricing.CacheWrite: t.CacheWrite,
		pricing.Output: output, pricing.Reasoning: t.Reasoning,
	} {
		if n == 0 {
			continue
		}
		k := bucket{day: u.day, res: u.res, provider: u.provider, model: u.model, typ: typ, signal: signal}
		sum, overflow := addChecked(agg[k], n)
		if overflow {
			return fmt.Errorf("analyze: token count overflow for %s/%s", u.provider, u.model)
		}
		agg[k] = sum
	}
	return nil
}

// price turns buckets into rows: team, price lookup and cost.
func price(agg map[bucket]int64, opts Options, warn *warnings) []Row {
	type unpricedKey struct{ provider, model, reason string }
	unpriced := map[unpricedKey]int64{}
	teams := map[source.Resource]string{}

	rows := make([]Row, 0, len(agg))
	for k, tokens := range agg {
		team, ok := teams[k.res]
		if !ok {
			team = opts.Teams.Team(map[string]string{
				"service.name":                k.res.ServiceName,
				"service.namespace":           k.res.ServiceNamespace,
				"k8s.namespace.name":          k.res.K8sNamespace,
				"deployment.environment.name": k.res.Environment,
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
	return rows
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
