package reconcile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/alexremn/spendd/internal/pricing"
)

// One page of GET /v1/organizations/analytics/cost: flat rows, one per day and group.
type analyticsPage struct {
	Data            *[]analyticsRow `json:"data"`
	HasMore         bool            `json:"has_more"`
	DataRefreshedAt *string         `json:"data_refreshed_at"`
}

type analyticsRow struct {
	StartingAt string          `json:"starting_at"`
	EndingAt   string          `json:"ending_at"`
	Group      json.RawMessage `json:"group"`
	Cost       *struct {
		Currency   string  `json:"currency"`
		Amount     string  `json:"amount"`      // after discounts
		ListAmount *string `json:"list_amount"` // at list price
	} `json:"cost"`
}

// isAnalytics reports whether the first JSON value in data is an analytics response. A cost
// report is an object with a data array too, but does not say how fresh it is.
func isAnalytics(data []byte) bool {
	var p struct {
		DataRefreshedAt json.RawMessage `json:"data_refreshed_at"`
	}
	// An error here comes back from the parser, with its position.
	_ = json.NewDecoder(bytes.NewReader(data)).Decode(&p)
	return len(p.DataRefreshedAt) > 0
}

// analyticsExport collects the pages of an analytics cost export.
type analyticsExport struct {
	*Export
	seen              map[string]bool // day and group of every row
	hasType, hasModel bool
	billed, list      *big.Rat // token costs of named models that have a list price
	refreshed         time.Time
}

func parseAnalyticsCost(data []byte) (*Export, error) {
	e := &analyticsExport{
		Export: &Export{Format: FormatAnalytics, Providers: []string{anthropicProvider}},
		seen:   map[string]bool{}, billed: new(big.Rat), list: new(big.Rat),
	}
	if err := decodePages(data, e.addPage); err != nil {
		return nil, err
	}
	if len(e.Lines) > 0 && !(e.hasType && e.hasModel) {
		return nil, errors.New("no result has both a model and a cost_type: re-export with group_by[]=model and group_by[]=cost_type, without them costs cannot be matched by model")
	}
	slices.Sort(e.Days)
	e.Days = slices.Compact(e.Days)
	// The response does not name the range it was asked for, so a day without rows is not covered.
	for _, d := range e.Days {
		e.Covered = append(e.Covered, ProviderDay{anthropicProvider, d})
	}
	e.warn()
	return e.Export, nil
}

func (e *analyticsExport) addPage(p analyticsPage) error {
	if p.Data == nil {
		return errors.New("no \"data\" array; not an analytics cost response")
	}
	for i, r := range *p.Data {
		if err := e.addRow(r); err != nil {
			return fmt.Errorf("row %d: %w", i+1, err)
		}
	}
	if p.DataRefreshedAt != nil {
		t, err := time.Parse(time.RFC3339, *p.DataRefreshedAt)
		if err != nil {
			return fmt.Errorf("data_refreshed_at %s is not an RFC 3339 time", quote(*p.DataRefreshedAt))
		}
		// Pages fetched at different times: the oldest says what all of them have.
		if e.refreshed.IsZero() || t.Before(e.refreshed) {
			e.refreshed = t.UTC()
		}
	}
	e.Incomplete = p.HasMore
	return nil
}

func (e *analyticsExport) addRow(r analyticsRow) error {
	if r.Cost == nil {
		return errors.New("no cost; not an analytics cost response")
	}
	day, err := bucketDay(r.StartingAt, r.EndingAt)
	if err != nil {
		return err
	}
	var group struct {
		Model    *string `json:"model"`
		CostType *string `json:"cost_type"`
	}
	var compact bytes.Buffer
	if json.Unmarshal(r.Group, &group) != nil || json.Compact(&compact, r.Group) != nil {
		return errors.New("group is not an object with a text model and cost_type")
	}
	id := day + compact.String()
	if e.seen[id] {
		return fmt.Errorf("%s has this group twice; overlapping exports would double the bill", day)
	}
	e.seen[id] = true
	e.Days = append(e.Days, day)

	l, err := costLine(day, costResult{Amount: r.Cost.Amount, Currency: r.Cost.Currency, CostType: group.CostType, Model: group.Model})
	if err != nil {
		return err
	}
	e.hasType = e.hasType || deref(group.CostType) != ""
	e.hasModel = e.hasModel || deref(group.Model) != ""
	if r.Cost.ListAmount != nil {
		list, err := parseAmount(*r.Cost.ListAmount)
		if err != nil {
			return fmt.Errorf("list_amount: %w", err)
		}
		if l.Kind == KindTokens {
			e.billed.Add(e.billed, l.Cost)
			e.list.Add(e.list, list.Quo(list, hundred))
		}
	}
	// Every model has a row for every cost type, most of them zero.
	if l.Cost.Sign() != 0 {
		e.Lines = append(e.Lines, l)
	}
	return nil
}

func (e *analyticsExport) warn() {
	if e.billed.Cmp(e.list) != 0 {
		e.Warnings = append(e.Warnings, fmt.Sprintf("the bill charges $%s for tokens that cost $%s at list price; attributed cost is at list price, so compare it with the list figure",
			pricing.Decimal(e.billed), pricing.Decimal(e.list)))
	}
	if len(e.Days) == 0 || e.refreshed.IsZero() {
		return
	}
	last := e.Days[len(e.Days)-1]
	start, _ := time.Parse(time.DateOnly, last) // bucketDay formatted it
	// The refresh time does not prove that every earlier call is in: Anthropic allows itself a day.
	if e.refreshed.Before(start.AddDate(0, 0, 2)) {
		e.Warnings = append(e.Warnings, fmt.Sprintf("the bill's data runs to %s and calls can take 24 hours to appear in it: the cost of %s may still grow", e.refreshed.Format(time.RFC3339), last))
	}
}
