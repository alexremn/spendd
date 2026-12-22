package analyze

import (
	"fmt"
	"math/big"
	"time"

	"github.com/alexremn/spendd/internal/pricing"
)

// CostCheck compares spendd's price of each counted call with the cost the call's span
// reported: OpenRouter Broadcast sends its charge, LiteLLM its own price. Calls that report
// no cost are not part of it.
type CostCheck struct {
	Calls    int      // calls that reported a cost and were priced in full
	Differ   int      // of Calls, those whose price is off the reported cost by more than costTolerance
	Unpriced int      // calls that reported a cost but have tokens without a price
	Reported *big.Rat // reported cost of Calls
	Priced   *big.Rat // spendd's price of Calls
}

// costTolerance is how far a call's price may be off its reported cost, relative to the
// reported cost, and still match: a source that rounds is not a wrong rate.
var costTolerance = big.NewRat(1, 1000)

// checkCosts prices every record that reported a cost on its own, as price prices the
// buckets, and warns per provider and model where calls differ.
func checkCosts(recs []record, found map[conventionKey]convention, prices *pricing.Table, warn *warnings) CostCheck {
	cc := CostCheck{Reported: new(big.Rat), Priced: new(big.Rat)}
	type group struct {
		calls, differ    int
		reported, priced big.Rat
	}
	groups := map[string]*group{}
	for _, r := range recs {
		reported, ok := new(big.Rat).SetString(r.cost)
		if !ok { // "": the span reported no cost
			continue
		}
		priced, ok := priceCall(r, found[conventionKey{r.emitter, r.provider}], prices)
		if !ok {
			cc.Unpriced++
			continue
		}
		name := orUnknown(r.provider) + "/" + orUnknown(r.model)
		g := groups[name]
		if g == nil {
			g = &group{}
			groups[name] = g
		}
		g.calls++
		g.reported.Add(&g.reported, reported)
		g.priced.Add(&g.priced, priced)
		cc.Calls++
		cc.Reported.Add(cc.Reported, reported)
		cc.Priced.Add(cc.Priced, priced)

		off := new(big.Rat).Sub(priced, reported)
		if off.Abs(off).Cmp(new(big.Rat).Mul(reported, costTolerance)) > 0 {
			g.differ++
			cc.Differ++
		}
	}
	for name, g := range groups {
		if g.differ > 0 {
			warn.add(fmt.Sprintf("COST CHECK %s: %d of %d calls differ by more than %s%% from the cost their spans reported (reported $%s, priced $%s); check its price entry, and whether the spans leave out cached tokens",
				name, g.differ, g.calls, new(big.Rat).Mul(costTolerance, big.NewRat(100, 1)).FloatString(1),
				g.reported.FloatString(6), g.priced.FloatString(6)))
		}
	}
	return cc
}

// warnLongPrompts names the models with calls whose prompt, cached tokens included, is over
// the size up to which the table's rates hold. Metrics and agents' spans are not checked:
// they sum up calls.
func warnLongPrompts(recs []record, found map[conventionKey]convention, prices *pricing.Table, warn *warnings) {
	type model struct {
		ref  string
		over int64
	}
	calls := map[model]int{}
	for _, r := range recs {
		d, _ := time.Parse(time.DateOnly, r.day)
		entry, ok := prices.Lookup(r.provider, r.model, d)
		if !ok || entry.LongContextOver == 0 || r.sum {
			continue
		}
		b := billable(r.tokens, found[conventionKey{r.emitter, r.provider}]) // in pricing.TokenTypes order
		if b[0]+b[1]+b[2]+b[3] > entry.LongContextOver {
			calls[model{entry.Ref(), entry.LongContextOver}]++
		}
	}
	for m, n := range calls {
		warn.add(fmt.Sprintf("LONG PROMPTS %s: %d calls had prompts over %d tokens, for which the provider charges more than the price used; their cost is too low",
			m.ref, n, m.over))
	}
}

// priceCall prices one record's tokens; false when one of its token types has no price.
func priceCall(r record, cv convention, prices *pricing.Table) (*big.Rat, bool) {
	d, _ := time.Parse(time.DateOnly, r.day)
	entry, found := prices.Lookup(r.provider, r.model, d)
	if !found {
		return nil, false
	}
	total := new(big.Rat)
	for i, n := range billable(r.tokens, cv) {
		if n == 0 {
			continue
		}
		rate, ok := entry.Rate(pricing.TokenTypes[i])
		if !ok {
			return nil, false
		}
		total.Add(total, pricing.Cost(n, rate))
	}
	return total, true
}
