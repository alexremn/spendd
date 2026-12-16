// Package output renders results as a human table, versioned JSON and FOCUS-style CSV.
package output

import (
	"fmt"
	"io"
	"math/big"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/alexremn/spendd/internal/analyze"
	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

// Dimension is a column rows can be grouped by in the table.
type Dimension string

const (
	DimDay         Dimension = "day"
	DimTeam        Dimension = "team"
	DimService     Dimension = "service"
	DimNamespace   Dimension = "namespace"
	DimEnvironment Dimension = "environment"
	DimProvider    Dimension = "provider"
	DimModel       Dimension = "model"
	DimTokenType   Dimension = "token_type"
)

// DefaultGroupBy answers the headline question: cost by team, service, model and token type.
var DefaultGroupBy = []Dimension{DimTeam, DimService, DimModel, DimTokenType}

var dimensions = map[Dimension]func(analyze.Row) string{
	DimDay:         func(r analyze.Row) string { return r.Day },
	DimTeam:        func(r analyze.Row) string { return r.Team },
	DimService:     func(r analyze.Row) string { return r.Service },
	DimNamespace:   func(r analyze.Row) string { return r.K8sNamespace },
	DimEnvironment: func(r analyze.Row) string { return r.Environment },
	DimProvider:    func(r analyze.Row) string { return r.Provider },
	DimModel:       func(r analyze.Row) string { return r.Model },
	DimTokenType:   func(r analyze.Row) string { return string(r.TokenType) },
}

// ParseGroupBy parses a comma-separated list of dimensions.
func ParseGroupBy(s string) ([]Dimension, error) {
	var dims []Dimension
	seen := map[Dimension]bool{}
	for _, part := range strings.Split(s, ",") {
		d := Dimension(strings.TrimSpace(part))
		if _, ok := dimensions[d]; !ok {
			return nil, fmt.Errorf("unknown group-by dimension %q (want any of day, team, service, namespace, environment, provider, model, token_type)", part)
		}
		if seen[d] {
			return nil, fmt.Errorf("group-by dimension %q given twice", d)
		}
		seen[d] = true
		dims = append(dims, d)
	}
	return dims, nil
}

type group struct {
	values   []string
	tokens   int64
	cost     *big.Rat
	unpriced int64 // tokens without a cost
}

// Table writes the analysis as a table grouped by dims, followed by totals, the counting
// summary and warnings.
func Table(w io.Writer, r *analyze.Result, dims []Dimension) error {
	groups := map[string]*group{}
	for _, row := range r.Rows {
		values := make([]string, len(dims))
		for i, d := range dims {
			values[i] = dimensions[d](row)
		}
		// Quoted, so a separator inside an untrusted name cannot merge two groups.
		k := fmt.Sprintf("%q", values)
		g, ok := groups[k]
		if !ok {
			g = &group{values: values, cost: new(big.Rat)}
			groups[k] = g
		}
		g.tokens += row.Tokens
		if row.Cost == nil {
			g.unpriced += row.Tokens
		} else {
			g.cost.Add(g.cost, row.Cost)
		}
	}

	sorted := make([]*group, 0, len(groups))
	for _, g := range groups {
		sorted = append(sorted, g)
	}
	typeOrder := map[string]int{}
	for i, t := range pricing.TokenTypes {
		typeOrder[string(t)] = i
	}
	sort.Slice(sorted, func(i, j int) bool {
		for n, d := range dims {
			a, b := sorted[i].values[n], sorted[j].values[n]
			if a == b {
				continue
			}
			if d == DimTokenType {
				return typeOrder[a] < typeOrder[b]
			}
			return a < b
		}
		return false
	})

	header := make([]string, 0, len(dims)+2)
	for _, d := range dims {
		header = append(header, strings.ToUpper(strings.ReplaceAll(string(d), "_", " ")))
	}
	header = append(header, "TOKENS", "COST (USD)")
	grid := [][]string{header}
	partial := false
	for _, g := range sorted {
		cost, marked := costCell(g.cost, g.unpriced, g.tokens)
		partial = partial || marked
		line := append(append([]string{}, g.values...), integer(g.tokens), cost)
		for i := range dims {
			if line[i] == "" {
				line[i] = "-"
			}
		}
		grid = append(grid, line)
	}
	t := r.Totals()
	total := make([]string, len(dims)+2)
	total[0] = "TOTAL"
	total[len(dims)] = integer(t.Tokens)
	cost, marked := costCell(t.Cost, t.UnpricedTokens, t.Tokens)
	total[len(dims)+1] = cost
	partial = partial || marked
	grid = append(grid, total)

	var b strings.Builder
	writeGrid(&b, grid, len(dims))
	if partial {
		b.WriteString("* excludes unpriced tokens\n")
	}
	b.WriteString("\n")
	writeSummary(&b, r, t)
	_, err := io.WriteString(w, b.String())
	return err
}

// costCell renders the cost of tokens of which unpriced have no price. A cost that leaves
// tokens out is marked, and a cost of nothing but unpriced tokens never reads as zero.
func costCell(cost *big.Rat, unpriced, tokens int64) (cell string, marked bool) {
	switch {
	case tokens > 0 && unpriced == tokens:
		return "unpriced", false
	case unpriced > 0:
		return money(cost) + " *", true
	}
	return money(cost), false
}

func writeSummary(b *strings.Builder, r *analyze.Result, t analyze.Totals) {
	if !r.Start.IsZero() {
		fmt.Fprintf(b, "Window:     %s .. %s (UTC)\n", r.Start.Format(time.RFC3339), r.End.Format(time.RFC3339))
	}
	if t.UnpricedTokens > 0 {
		fmt.Fprintf(b, "Unpriced:   %s tokens have no price and are NOT in the total\n", integer(t.UnpricedTokens))
	}
	if t.UnassignedCost.Sign() > 0 {
		fmt.Fprintf(b, "Unassigned: $%s (%s) matched no team\n", money(t.UnassignedCost), percent(t.UnassignedCost, t.Cost))
	}

	writeCostCheck(b, r.CostCheck)

	c := r.Counting
	var parts []string
	note := func(n int, what string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s %s", integer(int64(n)), what))
		}
	}
	note(c.SpansCounted, "spans counted")
	note(c.PointsCounted, "metric points counted")
	note(c.DuplicateSpans, "re-delivered spans dropped")
	note(c.AggregateSpans, "agent/aggregate spans skipped")
	note(c.WrapperSpans, "wrapper spans skipped")
	note(c.DownstreamSpans, "calls charged to the calling service")
	note(c.DuplicateResponses, "duplicate responses dropped")
	note(c.DuplicatePoints, "re-delivered points dropped")
	note(c.SpansNotSelected, "spans not used (metrics selected)")
	note(c.PointsNotSelected, "points not used (other signal or family selected)")
	note(c.DeprecatedSpans+c.DeprecatedPoints, "records used deprecated names")
	if len(parts) == 0 {
		parts = append(parts, "no token usage found")
	}
	fmt.Fprintf(b, "Counted:    %s\n", strings.Join(parts, " · "))
	fmt.Fprintf(b, "Semconv:    %s @ %s\n", source.SemconvSchemaURL, source.SemconvRef[:12])
	fmt.Fprintf(b, "Prices:     table %s, USD list prices\n", clean(r.PriceTableVersion))
	if len(r.Warnings) > 0 {
		b.WriteString("\nWarnings:\n")
		for _, w := range r.Warnings {
			fmt.Fprintf(b, "  ! %s\n", Clean(w))
		}
	}
}

// writeCostCheck writes how spendd's price compares with the cost calls reported, if any did.
func writeCostCheck(b *strings.Builder, cc analyze.CostCheck) {
	if cc.Calls+cc.Unpriced == 0 {
		return
	}
	if cc.Calls == 0 {
		fmt.Fprintf(b, "Cost check: %s calls reported a cost, none could be priced in full\n", integer(int64(cc.Unpriced)))
		return
	}
	line := fmt.Sprintf("%s calls match the cost their spans reported ($%s)", integer(int64(cc.Calls)), money(cc.Reported))
	if cc.Differ > 0 {
		line = fmt.Sprintf("%s of %s calls differ from the cost their spans reported (reported $%s, priced $%s)",
			integer(int64(cc.Differ)), integer(int64(cc.Calls)), money(cc.Reported), money(cc.Priced))
	}
	if cc.Unpriced > 0 {
		line += fmt.Sprintf(" · %s calls not priced in full", integer(int64(cc.Unpriced)))
	}
	fmt.Fprintf(b, "Cost check: %s\n", line)
}

// writeGrid writes rows as aligned columns; columns from firstNumeric on are right-aligned.
func writeGrid(b *strings.Builder, grid [][]string, firstNumeric int) {
	widths := make([]int, len(grid[0]))
	for _, line := range grid {
		for i, cell := range line {
			line[i] = Clean(cell)
			if n := len([]rune(line[i])); n > widths[i] {
				widths[i] = n
			}
		}
	}
	for _, line := range grid {
		var sb strings.Builder
		for i, cell := range line {
			pad := strings.Repeat(" ", widths[i]-len([]rune(cell)))
			if i > 0 {
				sb.WriteString("  ")
			}
			if i >= firstNumeric {
				sb.WriteString(pad + cell)
			} else {
				sb.WriteString(cell + pad)
			}
		}
		b.WriteString(strings.TrimRight(sb.String(), " "))
		b.WriteString("\n")
	}
}

// Clean replaces every character that can change how text is displayed with U+FFFD:
// control characters (terminal escape sequences), format characters (bidi overrides and
// isolates, directional marks, zero-width characters) and line and paragraph separators.
// Names come from telemetry, which is untrusted: a crafted service or model name could
// otherwise rewrite the terminal or make one name look like another.
func Clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}

// clean is Clean, under the name the rest of the package uses.
func clean(s string) string { return Clean(s) }

// money renders USD with four decimals and thousands separators.
func money(r *big.Rat) string {
	s := r.FloatString(4)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	whole, frac, _ := strings.Cut(s, ".")
	return sign + separate(whole) + "." + frac
}

func integer(n int64) string { return separate(fmt.Sprint(n)) }

// separate inserts thousands separators into a string of digits.
func separate(digits string) string {
	var b strings.Builder
	for i, d := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(d)
	}
	return b.String()
}

// percent renders part/whole as a percentage with one decimal; "n/a" when whole is zero.
func percent(part, whole *big.Rat) string {
	if whole.Sign() == 0 {
		return "n/a"
	}
	p := new(big.Rat).Quo(part, whole)
	p.Mul(p, big.NewRat(100, 1))
	return p.FloatString(1) + "%"
}
