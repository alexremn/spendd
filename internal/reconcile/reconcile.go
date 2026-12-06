package reconcile

import (
	"cmp"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"sort"
	"strings"

	"github.com/alexremn/spendd/internal/analyze"
	"github.com/alexremn/spendd/internal/pricing"
)

// Status says how billed and attributed cost compare for one day, provider and model.
type Status string

const (
	Matched         Status = "matched"
	UnderAttributed Status = "under_attributed" // billed more than telemetry explains
	OverAttributed  Status = "over_attributed"  // telemetry claims more than was billed
	NoTelemetry     Status = "no_telemetry"     // billed, no telemetry at all
	Unpriced        Status = "unpriced"         // billed, telemetry seen, but none of it has a price
	// PartiallyUnpriced is billed and within the tolerance of billed, but some telemetry
	// tokens have no price: their cost is missing, so the match is not shown to hold.
	PartiallyUnpriced Status = "partially_unpriced"
	NotBilled         Status = "not_billed" // telemetry, nothing billed
	Credit            Status = "credit"     // net billed amount is negative: a credit or refund, not usage
)

// tolerancePercent is how far attributed may be from billed, as a share of billed, and still
// count as matched.
// ponytail: fixed tolerance; make it a flag when someone needs a different one
const tolerancePercent = 1

// Row compares billed and attributed cost for one day, provider and model.
type Row struct {
	Day, Provider, Model             string
	Billed, Attributed, Unattributed *big.Rat // Unattributed = Billed − Attributed, negative when telemetry claims more
	Coverage                         *big.Rat // Attributed ÷ Billed; nil unless Billed is positive
	UnpricedTokens                   int64    // telemetry tokens for this key that had no price
	Status                           Status
	telemetry                        bool // in-scope telemetry was seen for this key, priced or not
	charged                          bool // the bill has a line with a non-zero cost for this key
}

// Other is billed cost that cannot be attributed to tokens of a model.
type Other struct {
	Day, Provider, Kind string
	Cost                *big.Rat
}

// Report is the outcome of a reconciliation. The money totals are over rows that are not
// credits. Shortfall and excess are summed separately, never netted: telemetry that
// over-claims one model does not explain another model's bill.
type Report struct {
	Format             string
	Providers, Days    []string
	Rows               []Row // sorted by day, provider, model
	Billed, Attributed *big.Rat
	Unattributed       *big.Rat // Σ max(Billed − Attributed, 0)
	OverAttributed     *big.Rat // Σ max(Attributed − Billed, 0)
	Coverage           *big.Rat // (Billed − Unattributed) ÷ Billed, the share of the bill telemetry explains; nil when Billed is zero
	Credits            *big.Rat // Σ Billed of credit rows; negative
	CreditAttributed   *big.Rat // Σ Attributed of credit rows: telemetry cost the totals above leave out
	Other              []Other  // aggregated by day, provider, kind; sorted
	OtherTotal         *big.Rat
	OutOfScope         *big.Rat // priced telemetry cost on days or providers the export does not cover
	UnpricedTokens     int64    // in-scope telemetry tokens without a price
	Warnings           []string // sorted
	PriceTableVersion  string
}

type key struct{ day, provider, model string }

// Run joins telemetry cost with billed cost by day, provider and model. Telemetry on a
// provider-day the export does not cover is left out and reported as out of scope.
// Neither input is modified.
func Run(res *analyze.Result, exp *Export) *Report {
	rep := &Report{
		Format:            exp.Format,
		Days:              slices.Clone(exp.Days),
		Billed:            new(big.Rat),
		Attributed:        new(big.Rat),
		Unattributed:      new(big.Rat),
		OverAttributed:    new(big.Rat),
		Credits:           new(big.Rat),
		CreditAttributed:  new(big.Rat),
		OtherTotal:        new(big.Rat),
		OutOfScope:        new(big.Rat),
		PriceTableVersion: res.PriceTableVersion,
	}
	providers := map[string]bool{}
	for _, p := range exp.Providers {
		providers[normalize(p)] = true
	}
	rep.Providers = slices.Sorted(maps.Keys(providers))
	// Scope comes from the export, not its lines: a covered provider-day without any cost
	// still makes its telemetry not billed rather than out of scope.
	covered := map[ProviderDay]bool{}
	for _, pd := range exp.Covered {
		covered[ProviderDay{normalize(pd.Provider), pd.Day}] = true
	}
	keys := map[key]*Row{}
	rep.bill(exp.Lines, keys)
	dayGap := rep.attribute(res.Rows, keys, covered, providers)
	rep.compare(keys)
	rep.warn(exp.Incomplete, dayGap, slices.Concat(exp.Warnings, res.Warnings))
	return rep
}

// bill adds the billed side: token lines to keys, everything else to Other.
func (rep *Report) bill(lines []Line, keys map[key]*Row) {
	type otherKey struct{ day, provider, kind string }
	others := map[otherKey]*big.Rat{}
	for _, l := range lines {
		p := normalize(l.Provider)
		if m := normalize(l.Model); l.Kind == KindTokens && m != "" {
			r := rowFor(keys, key{l.Day, p, m})
			r.Billed.Add(r.Billed, l.Cost)
			r.charged = r.charged || l.Cost.Sign() != 0
			continue
		}
		k := otherKey{l.Day, p, l.Kind}
		if others[k] == nil {
			others[k] = new(big.Rat)
		}
		others[k].Add(others[k], l.Cost)
	}
	for k, cost := range others {
		rep.Other = append(rep.Other, Other{Day: k.day, Provider: k.provider, Kind: k.kind, Cost: cost})
		rep.OtherTotal.Add(rep.OtherTotal, cost)
	}
	slices.SortFunc(rep.Other, func(a, b Other) int {
		return cmp.Or(strings.Compare(a.Day, b.Day), strings.Compare(a.Provider, b.Provider), strings.Compare(a.Kind, b.Kind))
	})
}

// attribute adds the telemetry side for in-scope rows. It reports whether telemetry of a
// billed provider fell on a day the export does not cover for that provider.
func (rep *Report) attribute(rows []analyze.Row, keys map[key]*Row, covered map[ProviderDay]bool, providers map[string]bool) (dayGap bool) {
	for _, r := range rows {
		p := normalize(r.Provider)
		if !covered[ProviderDay{p, r.Day}] {
			dayGap = dayGap || providers[p]
			if r.Cost != nil {
				rep.OutOfScope.Add(rep.OutOfScope, r.Cost)
			}
			continue
		}
		row := rowFor(keys, key{r.Day, p, normalize(r.Model)})
		row.telemetry = true
		if r.Cost == nil {
			row.UnpricedTokens += r.Tokens
			rep.UnpricedTokens += r.Tokens
			continue
		}
		row.Attributed.Add(row.Attributed, r.Cost)
	}
	return dayGap
}

func rowFor(keys map[key]*Row, k key) *Row {
	if r, ok := keys[k]; ok {
		return r
	}
	r := &Row{Day: k.day, Provider: k.provider, Model: k.model, Billed: new(big.Rat), Attributed: new(big.Rat)}
	keys[k] = r
	return r
}

// compare derives the difference, coverage and status of every key, and the totals. A key
// without telemetry and without a non-zero bill line, such as a zero-cost CSV row, has
// nothing to compare and gets no row. Lines that net to zero still get one.
func (rep *Report) compare(keys map[key]*Row) {
	for _, r := range keys {
		if !r.charged && !r.telemetry {
			continue
		}
		r.Unattributed = new(big.Rat).Sub(r.Billed, r.Attributed)
		if r.Billed.Sign() > 0 {
			r.Coverage = new(big.Rat).Quo(r.Attributed, r.Billed)
		}
		r.Status = status(r)
		rep.Rows = append(rep.Rows, *r)
		rep.total(r)
	}
	if rep.Billed.Sign() > 0 {
		explained := new(big.Rat).Sub(rep.Billed, rep.Unattributed)
		rep.Coverage = explained.Quo(explained, rep.Billed)
	}
	slices.SortFunc(rep.Rows, func(a, b Row) int {
		return cmp.Or(strings.Compare(a.Day, b.Day), strings.Compare(a.Provider, b.Provider), strings.Compare(a.Model, b.Model))
	})
}

// total adds a row to the report totals; credits are kept apart so they cannot shrink the
// bill that telemetry is measured against.
func (rep *Report) total(r *Row) {
	if r.Status == Credit {
		rep.Credits.Add(rep.Credits, r.Billed)
		rep.CreditAttributed.Add(rep.CreditAttributed, r.Attributed)
		return
	}
	rep.Billed.Add(rep.Billed, r.Billed)
	rep.Attributed.Add(rep.Attributed, r.Attributed)
	if r.Unattributed.Sign() > 0 {
		rep.Unattributed.Add(rep.Unattributed, r.Unattributed)
	} else {
		rep.OverAttributed.Sub(rep.OverAttributed, r.Unattributed)
	}
}

func status(r *Row) Status {
	billed, attributed := r.Billed.Sign(), r.Attributed.Sign()
	switch {
	case billed < 0:
		return Credit
	case billed > 0 && attributed == 0 && r.UnpricedTokens > 0:
		return Unpriced
	case billed > 0 && attributed == 0:
		return NoTelemetry
	case !r.charged: // compare keeps such a row only when it has telemetry
		return NotBilled
	}
	limit := new(big.Rat).Mul(r.Billed, big.NewRat(tolerancePercent, 100))
	switch diff := new(big.Rat).Abs(r.Unattributed); {
	case diff.Cmp(limit) <= 0 && r.UnpricedTokens > 0:
		return PartiallyUnpriced
	case diff.Cmp(limit) <= 0:
		return Matched
	case r.Unattributed.Sign() > 0:
		return UnderAttributed
	}
	return OverAttributed
}

// warn collects the reconciliation's own warnings and carries over those of the export and
// the analysis: dropped spans or a sampling mismatch are usually the explanation for a gap.
func (rep *Report) warn(incomplete, dayGap bool, carried []string) {
	count := map[Status]int{}
	for _, r := range rep.Rows {
		count[r.Status]++
	}
	var w []string
	if rep.OutOfScope.Sign() > 0 {
		w = append(w, fmt.Sprintf("$%s of priced telemetry cost is for providers or days the billing export does not cover; it was not reconciled", pricing.Decimal(rep.OutOfScope)))
	}
	if dayGap && rep.Format == FormatCSV {
		w = append(w, "telemetry of a billed provider falls on days the CSV bill has no rows for that provider: a CSV covers only the provider-days it lists; a row with an empty model and cost_usd 0 covers a day without cost")
	}
	if rep.CreditAttributed.Sign() > 0 {
		w = append(w, fmt.Sprintf("$%s of priced telemetry cost is on credit rows (the bill's net for the model and day is negative); like the credits, it is not in the attributed total", pricing.Decimal(rep.CreditAttributed)))
	}
	if rep.UnpricedTokens > 0 {
		w = append(w, fmt.Sprintf("%d in-scope telemetry tokens have no price, so attributed cost is understated; add the models with --prices", rep.UnpricedTokens))
	}
	if n := count[OverAttributed]; n > 0 {
		w = append(w, fmt.Sprintf("over_attributed for %d of %d rows: telemetry claims more than was billed (a discounted tier such as batch, duplicate telemetry, or a stale price)", n, len(rep.Rows)))
	}
	if n := count[NotBilled]; n > 0 {
		w = append(w, fmt.Sprintf("not_billed for %d of %d rows: telemetry cost with nothing billed for the model (a model name mismatch between telemetry and billing, or billing lag)", n, len(rep.Rows)))
	}
	if incomplete {
		w = append(w, "the billing export is incomplete: its last page has has_more=true, so later days are missing and were not reconciled")
	}
	w = append(w, carried...)
	sort.Strings(w)
	rep.Warnings = slices.Compact(w)
}
