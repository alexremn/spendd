package output

import (
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"strings"

	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/reconcile"
)

// ReconcileTable writes a reconciliation as a table by day and model, followed by a summary
// and warnings.
func ReconcileTable(w io.Writer, rep *reconcile.Report) error {
	multi := len(rep.Providers) > 1
	header := []string{"DAY"}
	if multi {
		header = append(header, "PROVIDER")
	}
	firstNumeric := len(header) + 1 // after MODEL
	header = append(header, "MODEL", "BILLED", "ATTRIBUTED", "UNATTRIBUTED", "COVERAGE", "STATUS")

	grid := [][]string{header}
	for _, r := range rep.Rows {
		line := []string{r.Day}
		if multi {
			line = append(line, r.Provider)
		}
		line = append(line, r.Model, money(r.Billed), money(r.Attributed), money(r.Unattributed),
			percent(r.Attributed, r.Billed), string(r.Status))
		grid = append(grid, line)
	}
	total := make([]string, len(header))
	total[0] = "TOTAL"
	copy(total[firstNumeric:], []string{money(rep.Billed), money(rep.Attributed), money(rep.Unattributed), percent(rep.Attributed, rep.Billed)})
	grid = append(grid, total)
	// writeGrid right-aligns every column from the first numeric one on; STATUS is text.
	reconcilePadRight(grid, len(header)-1)

	var b strings.Builder
	writeGrid(&b, grid, firstNumeric)
	b.WriteString("\n")
	writeReconcileSummary(&b, rep)
	_, err := io.WriteString(w, b.String())
	return err
}

// reconcilePadRight pads column i to a common width so it reads left-aligned.
func reconcilePadRight(grid [][]string, i int) {
	width := 0
	for _, line := range grid {
		width = max(width, len([]rune(line[i])))
	}
	for _, line := range grid {
		line[i] += strings.Repeat(" ", width-len([]rune(line[i])))
	}
}

func writeReconcileSummary(b *strings.Builder, rep *reconcile.Report) {
	writeReconcileUnattributed(b, rep.Billed, rep.Unattributed)
	fmt.Fprintf(b, "Billing:      %s · %s · %s\n", clean(rep.Format), clean(strings.Join(rep.Providers, ", ")), clean(reconcileDayRange(rep.Days)))
	if len(rep.Other) > 0 {
		fmt.Fprintf(b, "Not token-attributable: $%s\n", money(rep.OtherTotal))
		grid := make([][]string, 0, len(rep.Other))
		for _, o := range rep.Other {
			grid = append(grid, []string{o.Day, o.Provider, o.Kind, "$" + money(o.Cost)})
		}
		var g strings.Builder
		writeGrid(&g, grid, 3)
		for _, line := range strings.Split(strings.TrimSuffix(g.String(), "\n"), "\n") {
			b.WriteString("  " + line + "\n")
		}
	}
	fmt.Fprintf(b, "Prices:       table %s, USD list prices\n", clean(rep.PriceTableVersion))
	if len(rep.Warnings) > 0 {
		b.WriteString("\nWarnings:\n")
		for _, w := range rep.Warnings {
			fmt.Fprintf(b, "  ! %s\n", clean(w))
		}
	}
}

func writeReconcileUnattributed(b *strings.Builder, billed, unattributed *big.Rat) {
	switch {
	case unattributed.Sign() > 0:
		fmt.Fprintf(b, "Unattributed: $%s of $%s billed token spend (%s) is not explained by telemetry\n",
			money(unattributed), money(billed), percent(unattributed, billed))
	case unattributed.Sign() < 0:
		fmt.Fprintf(b, "Unattributed: none; telemetry claims $%s more than the $%s of billed token spend\n",
			money(new(big.Rat).Neg(unattributed)), money(billed))
	case billed.Sign() == 0:
		b.WriteString("Unattributed: none; the export has no billed token spend\n")
	default:
		fmt.Fprintf(b, "Unattributed: none; telemetry explains all $%s of billed token spend\n", money(billed))
	}
}

func reconcileDayRange(days []string) string {
	switch len(days) {
	case 0:
		return "no days"
	case 1:
		return days[0] + " (1 day)"
	}
	return fmt.Sprintf("%s .. %s (%d days)", days[0], days[len(days)-1], len(days))
}

type reconcileDoc struct {
	SchemaVersion string           `json:"schema_version"`
	Kind          string           `json:"kind"`
	Billing       reconcileBilling `json:"billing"`
	Pricing       reconcilePricing `json:"pricing"`
	Totals        reconcileTotals  `json:"totals"`
	Rows          []reconcileRow   `json:"rows"`
	Other         []reconcileOther `json:"other"`
	Warnings      []string         `json:"warnings"`
}

type reconcileBilling struct {
	Format    string   `json:"format"`
	Providers []string `json:"providers"`
	Days      []string `json:"days"`
}

type reconcilePricing struct {
	TableVersion string `json:"table_version"`
	Currency     string `json:"currency"`
}

type reconcileTotals struct {
	BilledUSD       string  `json:"billed_usd"`
	AttributedUSD   string  `json:"attributed_usd"`
	UnattributedUSD string  `json:"unattributed_usd"`
	Coverage        *string `json:"coverage"`
	OtherUSD        string  `json:"other_usd"`
	OutOfScopeUSD   string  `json:"out_of_scope_usd"`
	UnpricedTokens  int64   `json:"unpriced_tokens"`
}

type reconcileRow struct {
	Day             string  `json:"day"`
	Provider        string  `json:"provider"`
	Model           string  `json:"model"`
	BilledUSD       string  `json:"billed_usd"`
	AttributedUSD   string  `json:"attributed_usd"`
	UnattributedUSD string  `json:"unattributed_usd"`
	Coverage        *string `json:"coverage"`
	Status          string  `json:"status"`
	UnpricedTokens  int64   `json:"unpriced_tokens"`
}

type reconcileOther struct {
	Day      string `json:"day"`
	Provider string `json:"provider"`
	Kind     string `json:"kind"`
	CostUSD  string `json:"cost_usd"`
}

// ReconcileJSON writes a reconciliation as versioned, deterministic JSON. Money is an exact
// decimal string; coverage is a ratio rounded to four decimals, null when nothing was billed.
func ReconcileJSON(w io.Writer, rep *reconcile.Report) error {
	doc := reconcileDoc{
		SchemaVersion: SchemaVersion,
		Kind:          "reconciliation",
		Billing: reconcileBilling{
			Format:    rep.Format,
			Providers: append([]string{}, rep.Providers...),
			Days:      append([]string{}, rep.Days...),
		},
		Pricing: reconcilePricing{TableVersion: rep.PriceTableVersion, Currency: "USD"},
		Totals: reconcileTotals{
			BilledUSD:       pricing.Decimal(rep.Billed),
			AttributedUSD:   pricing.Decimal(rep.Attributed),
			UnattributedUSD: pricing.Decimal(rep.Unattributed),
			Coverage:        reconcileCoverage(rep.Attributed, rep.Billed),
			OtherUSD:        pricing.Decimal(rep.OtherTotal),
			OutOfScopeUSD:   pricing.Decimal(rep.OutOfScope),
			UnpricedTokens:  rep.UnpricedTokens,
		},
		Rows:     make([]reconcileRow, 0, len(rep.Rows)),
		Other:    make([]reconcileOther, 0, len(rep.Other)),
		Warnings: append([]string{}, rep.Warnings...),
	}
	for _, r := range rep.Rows {
		doc.Rows = append(doc.Rows, reconcileRow{
			Day: r.Day, Provider: r.Provider, Model: r.Model,
			BilledUSD: pricing.Decimal(r.Billed), AttributedUSD: pricing.Decimal(r.Attributed),
			UnattributedUSD: pricing.Decimal(r.Unattributed), Coverage: reconcileCoverage(r.Attributed, r.Billed),
			Status: string(r.Status), UnpricedTokens: r.UnpricedTokens,
		})
	}
	for _, o := range rep.Other {
		doc.Other = append(doc.Other, reconcileOther{Day: o.Day, Provider: o.Provider, Kind: o.Kind, CostUSD: pricing.Decimal(o.Cost)})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

func reconcileCoverage(attributed, billed *big.Rat) *string {
	if billed.Sign() == 0 {
		return nil
	}
	s := new(big.Rat).Quo(attributed, billed).FloatString(4)
	return &s
}
