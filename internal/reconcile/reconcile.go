package reconcile

import (
	"cmp"
	"fmt"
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
	NotBilled       Status = "not_billed"       // telemetry, nothing billed
)

// tolerancePercent is how far attributed may be from billed, as a share of billed, and still
// count as matched.
// ponytail: fixed tolerance; make it a flag when someone needs a different one
const tolerancePercent = 1

// Row compares billed and attributed cost for one day, provider and model.
type Row struct {
	Day, Provider, Model             string
	Billed, Attributed, Unattributed *big.Rat // Unattributed = Billed − Attributed
	Coverage                         *big.Rat // Attributed ÷ Billed; nil when Billed is zero
	UnpricedTokens                   int64    // telemetry tokens for this key that had no price
	Status                           Status
}

// Other is billed cost that cannot be attributed to tokens of a model.
type Other struct {
	Day, Provider, Kind string
	Cost                *big.Rat
}

// Report is the outcome of a reconciliation.
type Report struct {
	Format                           string
	Providers, Days                  []string
	Rows                             []Row    // sorted by day, provider, model
	Billed, Attributed, Unattributed *big.Rat // sums over Rows
	Other                            []Other  // aggregated by day, provider, kind; sorted
	OtherTotal                       *big.Rat
	OutOfScope                       *big.Rat // priced telemetry cost on days or providers the export does not cover
	UnpricedTokens                   int64    // in-scope telemetry tokens without a price
	Warnings                         []string // sorted
	PriceTableVersion                string
}

type key struct{ day, provider, model string }

// Run joins telemetry cost with billed cost by day, provider and model. Telemetry for a
// provider or day the export does not cover is left out and reported as out of scope.
// Neither input is modified.
func Run(res *analyze.Result, exp *Export) *Report {
	rep := &Report{
		Format:            exp.Format,
		Days:              slices.Clone(exp.Days),
		Billed:            new(big.Rat),
		Attributed:        new(big.Rat),
		Unattributed:      new(big.Rat),
		OtherTotal:        new(big.Rat),
		OutOfScope:        new(big.Rat),
		PriceTableVersion: res.PriceTableVersion,
	}
	keys := map[key]*Row{}
	providers := rep.bill(exp.Lines, keys)
	rep.attribute(res.Rows, keys, providers)
	rep.compare(keys)
	rep.warn(exp.Incomplete, res.Warnings)
	return rep
}

// bill adds the billed side: token lines to keys, everything else to Other. It returns the
// providers the export covers.
func (rep *Report) bill(lines []Line, keys map[key]*Row) map[string]bool {
	type otherKey struct{ day, provider, kind string }
	others := map[otherKey]*big.Rat{}
	providers := map[string]bool{}
	for _, l := range lines {
		p := normalize(l.Provider)
		providers[p] = true
		if m := normalize(l.Model); l.Kind == KindTokens && m != "" {
			r := rowFor(keys, key{l.Day, p, m})
			r.Billed.Add(r.Billed, l.Cost)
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
	for p := range providers {
		rep.Providers = append(rep.Providers, p)
	}
	sort.Strings(rep.Providers)
	return providers
}

// attribute adds the telemetry side for in-scope rows.
func (rep *Report) attribute(rows []analyze.Row, keys map[key]*Row, providers map[string]bool) {
	days := map[string]bool{}
	for _, d := range rep.Days {
		days[d] = true
	}
	for _, r := range rows {
		p := normalize(r.Provider)
		if !providers[p] || !days[r.Day] {
			if r.Cost != nil {
				rep.OutOfScope.Add(rep.OutOfScope, r.Cost)
			}
			continue
		}
		row := rowFor(keys, key{r.Day, p, normalize(r.Model)})
		if r.Cost == nil {
			row.UnpricedTokens += r.Tokens
			rep.UnpricedTokens += r.Tokens
			continue
		}
		row.Attributed.Add(row.Attributed, r.Cost)
	}
}

func rowFor(keys map[key]*Row, k key) *Row {
	if r, ok := keys[k]; ok {
		return r
	}
	r := &Row{Day: k.day, Provider: k.provider, Model: k.model, Billed: new(big.Rat), Attributed: new(big.Rat)}
	keys[k] = r
	return r
}

// compare derives the difference, coverage and status of every key, and the totals.
func (rep *Report) compare(keys map[key]*Row) {
	for _, r := range keys {
		r.Unattributed = new(big.Rat).Sub(r.Billed, r.Attributed)
		if r.Billed.Sign() != 0 {
			r.Coverage = new(big.Rat).Quo(r.Attributed, r.Billed)
		}
		r.Status = status(r)
		rep.Rows = append(rep.Rows, *r)
		rep.Billed.Add(rep.Billed, r.Billed)
		rep.Attributed.Add(rep.Attributed, r.Attributed)
	}
	rep.Unattributed.Sub(rep.Billed, rep.Attributed)
	slices.SortFunc(rep.Rows, func(a, b Row) int {
		return cmp.Or(strings.Compare(a.Day, b.Day), strings.Compare(a.Provider, b.Provider), strings.Compare(a.Model, b.Model))
	})
}

func status(r *Row) Status {
	billed, attributed := r.Billed.Sign(), r.Attributed.Sign()
	switch {
	case billed > 0 && attributed == 0 && r.UnpricedTokens > 0:
		return Unpriced
	case billed > 0 && attributed == 0:
		return NoTelemetry
	case billed == 0 && attributed > 0, billed == 0 && attributed == 0 && r.UnpricedTokens > 0:
		return NotBilled
	}
	limit := new(big.Rat).Abs(r.Billed)
	limit.Mul(limit, big.NewRat(tolerancePercent, 100))
	switch diff := new(big.Rat).Abs(r.Unattributed); {
	case diff.Cmp(limit) <= 0:
		return Matched
	case r.Unattributed.Sign() > 0:
		return UnderAttributed
	}
	return OverAttributed
}

// warn collects the reconciliation's own warnings and carries over those of the analysis:
// dropped spans or a sampling mismatch are usually the explanation for a gap.
func (rep *Report) warn(incomplete bool, analysis []string) {
	count := map[Status]int{}
	for _, r := range rep.Rows {
		count[r.Status]++
	}
	var w []string
	if rep.OutOfScope.Sign() > 0 {
		w = append(w, fmt.Sprintf("$%s of priced telemetry cost is for providers or days the billing export does not cover; it was not reconciled", pricing.Decimal(rep.OutOfScope)))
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
	w = append(w, analysis...)
	sort.Strings(w)
	rep.Warnings = slices.Compact(w)
}
