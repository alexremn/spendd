package output

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/alexremn/spendd/internal/analyze"
	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

// FocusVersion is the FOCUS specification version the CSV columns are taken from.
const FocusVersion = "1.4"

// tokensPerPricingUnit is the block prices are quoted in (PricingUnit "1000000 Tokens").
const tokensPerPricingUnit = 1_000_000

// focusColumns are FOCUS 1.4 column IDs followed by x_ custom columns for everything
// token-specific; the spec reserves unprefixed names for its own columns.
var focusColumns = []string{
	"BillingCurrency", "ChargeCategory", "ChargeDescription", "ChargeFrequency",
	"ChargePeriodStart", "ChargePeriodEnd", "ConsumedQuantity", "ConsumedUnit",
	"ListCost", "ListUnitPrice", "PricingQuantity", "PricingUnit",
	"ServiceCategory", "ServiceSubcategory", "ServiceProviderName", "Tags",
	"x_Team", "x_Unassigned", "x_ServiceName", "x_ServiceNamespace", "x_K8sNamespace", "x_Environment",
	"x_GenAiProviderName", "x_GenAiModel", "x_GenAiTokenType", "x_CostSource",
	"x_PriceRef", "x_PriceTableVersion", "x_Signal", "x_SemconvSchemaUrl",
}

// FocusCSV writes one FOCUS-style record per row. It is not a conformant FOCUS dataset:
// costs are list-price estimates from telemetry, so only ListCost is filled and the billed,
// effective and contracted cost columns are left out.
func FocusCSV(w io.Writer, r *analyze.Result) error {
	records := make([][]string, 0, len(r.Rows)+1)
	records = append(records, focusColumns)
	for _, row := range r.Rows {
		rec, err := focusRecord(row, r.PriceTableVersion)
		if err != nil {
			return err
		}
		records = append(records, rec)
	}
	if err := csv.NewWriter(w).WriteAll(records); err != nil {
		return fmt.Errorf("write focus csv: %w", err)
	}
	return nil
}

// focusRecord renders one row in focusColumns order. ListCost and ListUnitPrice stay
// empty for unpriced rows: an unknown price must never read as zero.
func focusRecord(row analyze.Row, priceTable string) ([]string, error) {
	start, err := time.Parse(time.DateOnly, row.Day)
	if err != nil {
		return nil, fmt.Errorf("focus csv: row day: %w", err)
	}
	var listCost, unitPrice string
	if row.Cost != nil {
		listCost = pricing.Decimal(row.Cost)
		if row.Tokens > 0 {
			unitPrice = pricing.Decimal(new(big.Rat).Mul(row.Cost, big.NewRat(tokensPerPricingUnit, row.Tokens)))
		}
	}
	return []string{
		"USD", "Usage",
		csvCell(fmt.Sprintf("%s %s tokens (list-price estimate from telemetry)", row.Model, row.TokenType)),
		"Usage-Based",
		start.Format(time.RFC3339),
		start.AddDate(0, 0, 1).Format(time.RFC3339), // FOCUS periods end exclusively
		strconv.FormatInt(row.Tokens, 10), "Tokens",
		listCost, unitPrice,
		pricing.Decimal(big.NewRat(row.Tokens, tokensPerPricingUnit)), "1000000 Tokens",
		"AI and Machine Learning", "Generative AI",
		csvCell(row.Provider), csvCell(focusTags(row)),
		csvCell(row.Team), strconv.FormatBool(row.Unassigned), csvCell(row.Service), csvCell(row.ServiceNamespace),
		csvCell(row.K8sNamespace), csvCell(row.Environment),
		csvCell(row.Provider), csvCell(row.Model), csvCell(string(row.TokenType)),
		"telemetry-estimate",
		csvCell(row.PriceRef), csvCell(priceTable), csvCell(row.Signal),
		source.SemconvSchemaURL,
	}, nil
}

// focusTags renders the attribution dimensions as the FOCUS Tags JSON object. encoding/json
// sorts map keys, so the output is deterministic.
func focusTags(row analyze.Row) string {
	tags := map[string]string{}
	for k, v := range map[string]string{
		"environment": row.Environment, "k8s_namespace": row.K8sNamespace,
		"service": row.Service, "team": row.Team,
	} {
		if v != "" {
			tags[k] = Clean(v)
		}
	}
	b, _ := json.Marshal(tags) // a map of strings always marshals
	return string(b)
}

// csvCell neutralises a CSV cell built from untrusted telemetry. Spreadsheets evaluate a
// cell starting with =, +, -, @, tab or carriage return as a formula, some after skipping
// leading whitespace; a leading single quote makes it text (OWASP CSV injection guidance).
// Control and format characters are replaced as in the table.
func csvCell(s string) string {
	cleaned := Clean(s)
	// Past leading spaces and the U+FFFD that Clean put in place of tabs and other controls.
	first := strings.TrimLeft(cleaned, " \uFFFD")
	if (s != "" && strings.IndexByte("\t\r", s[0]) >= 0) || (first != "" && strings.IndexByte("=+-@", first[0]) >= 0) {
		return "'" + cleaned
	}
	return cleaned
}
