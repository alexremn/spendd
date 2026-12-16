package output

import (
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"time"

	"github.com/alexremn/spendd/internal/analyze"
	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

// SchemaVersion identifies the JSON layout. Bump it on any incompatible change.
const SchemaVersion = "spendd/v1alpha1"

// semconvStability is the stability level of the pinned GenAI conventions; the pin is a
// commit of a repository that has not released yet.
const semconvStability = "development"

// The structs fix the field order of the output; maps would be sorted alphabetically.
type analysisJSON struct {
	SchemaVersion string        `json:"schema_version"`
	Kind          string        `json:"kind"`
	Semconv       semconvJSON   `json:"semconv"`
	Pricing       pricingJSON   `json:"pricing"`
	Window        windowJSON    `json:"window"`
	Totals        totalsJSON    `json:"totals"`
	Counting      countingJSON  `json:"counting"`
	CostCheck     costCheckJSON `json:"cost_check"`
	Rows          []rowJSON     `json:"rows"`
	Warnings      []string      `json:"warnings"`
}

type semconvJSON struct {
	Repository              string   `json:"repository"`
	Ref                     string   `json:"ref"`
	SchemaURL               string   `json:"schema_url"`
	Stability               string   `json:"stability"`
	DeprecatedNamesAccepted []string `json:"deprecated_names_accepted"`
}

type pricingJSON struct {
	TableVersion string `json:"table_version"`
	Currency     string `json:"currency"`
	Unit         string `json:"unit"`
}

// windowJSON holds RFC 3339 timestamps; null when nothing was counted.
type windowJSON struct {
	Start *string `json:"start"`
	End   *string `json:"end"`
}

type totalsJSON struct {
	Tokens            int64  `json:"tokens"`
	CostUSD           string `json:"cost_usd"`
	UnpricedTokens    int64  `json:"unpriced_tokens"`
	UnassignedCostUSD string `json:"unassigned_cost_usd"`
}

// countingJSON has exactly the fields of analyze.Counting, in the same order: JSON converts
// one into the other, which stops compiling when a counter is added to only one of them.
type countingJSON struct {
	SpansSeen          int `json:"spans_seen"`
	UsageSpans         int `json:"usage_spans"`
	SpansCounted       int `json:"spans_counted"`
	DuplicateSpans     int `json:"duplicate_spans"`
	AggregateSpans     int `json:"aggregate_spans"`
	WrapperSpans       int `json:"wrapper_spans"`
	DownstreamSpans    int `json:"downstream_spans"`
	DuplicateResponses int `json:"duplicate_responses"`
	SpansNotSelected   int `json:"spans_not_selected"`
	InvalidSpans       int `json:"invalid_spans"`
	DeprecatedSpans    int `json:"deprecated_spans"`

	PointsSeen        int `json:"points_seen"`
	PointsCounted     int `json:"points_counted"`
	DuplicatePoints   int `json:"duplicate_points"`
	PointsNotSelected int `json:"points_not_selected"`
	InvalidPoints     int `json:"invalid_points"`
	DeprecatedPoints  int `json:"deprecated_points"`

	ExclusiveTotals   int `json:"exclusive_totals"`
	LogPayloads       int `json:"log_payloads"`
	UnknownPayloads   int `json:"unknown_payloads"`
	RejectedRequests  int `json:"rejected_requests"`
	TruncatedRequests int `json:"truncated_requests"`
	EmptyFiles        int `json:"empty_files"`
}

// costCheckJSON compares spendd's price of each call with the cost its span reported.
type costCheckJSON struct {
	Calls           int    `json:"calls"`
	DifferingCalls  int    `json:"differing_calls"`
	UnpricedCalls   int    `json:"unpriced_calls"`
	ReportedCostUSD string `json:"reported_cost_usd"`
	PricedCostUSD   string `json:"priced_cost_usd"`
}

// rowJSON is one cost bucket. CostUSD and PriceRef are null when the row is unpriced:
// an unknown price must never read as zero.
type rowJSON struct {
	Day              string            `json:"day"`
	Team             string            `json:"team"`
	Unassigned       bool              `json:"unassigned"`
	Service          string            `json:"service"`
	ServiceNamespace string            `json:"service_namespace"`
	K8sNamespace     string            `json:"k8s_namespace"`
	Environment      string            `json:"environment"`
	Provider         string            `json:"provider"`
	Model            string            `json:"model"`
	TokenType        pricing.TokenType `json:"token_type"`
	Tokens           int64             `json:"tokens"`
	CostUSD          *string           `json:"cost_usd"`
	Unpriced         bool              `json:"unpriced"`
	PriceRef         *string           `json:"price_ref"`
	Signal           string            `json:"signal"`
}

// JSON writes the analysis as versioned, deterministic JSON at full granularity. Strings
// from telemetry are written as they are; JSON escaping keeps control characters inert.
func JSON(w io.Writer, r *analyze.Result) error {
	t := r.Totals()
	doc := analysisJSON{
		SchemaVersion: SchemaVersion,
		Kind:          "analysis",
		Semconv: semconvJSON{
			Repository:              source.SemconvRepository,
			Ref:                     source.SemconvRef,
			SchemaURL:               source.SemconvSchemaURL,
			Stability:               semconvStability,
			DeprecatedNamesAccepted: append([]string{}, source.DeprecatedNames...),
		},
		// pricing.Parse only accepts USD per 1M tokens.
		Pricing: pricingJSON{TableVersion: r.PriceTableVersion, Currency: "USD", Unit: "per_1m_tokens"},
		Window:  windowJSON{Start: timestamp(r.Start), End: timestamp(r.End)},
		Totals: totalsJSON{
			Tokens:            t.Tokens,
			CostUSD:           pricing.Decimal(t.Cost),
			UnpricedTokens:    t.UnpricedTokens,
			UnassignedCostUSD: pricing.Decimal(t.UnassignedCost),
		},
		Counting: countingJSON(r.Counting),
		CostCheck: costCheckJSON{
			Calls: r.CostCheck.Calls, DifferingCalls: r.CostCheck.Differ, UnpricedCalls: r.CostCheck.Unpriced,
			ReportedCostUSD: decimalOrZero(r.CostCheck.Reported), PricedCostUSD: decimalOrZero(r.CostCheck.Priced),
		},
		Rows:     make([]rowJSON, 0, len(r.Rows)),
		Warnings: append([]string{}, r.Warnings...),
	}
	for _, row := range r.Rows {
		doc.Rows = append(doc.Rows, newRowJSON(row))
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return fmt.Errorf("write json: %w", err)
	}
	return nil
}

func newRowJSON(row analyze.Row) rowJSON {
	out := rowJSON{
		Day: row.Day, Team: row.Team, Unassigned: row.Unassigned,
		Service: row.Service, ServiceNamespace: row.ServiceNamespace,
		K8sNamespace: row.K8sNamespace, Environment: row.Environment,
		Provider: row.Provider, Model: row.Model,
		TokenType: row.TokenType, Tokens: row.Tokens,
		Unpriced: row.Cost == nil, Signal: row.Signal,
	}
	if row.Cost != nil {
		cost, ref := pricing.Decimal(row.Cost), row.PriceRef
		out.CostUSD, out.PriceRef = &cost, &ref
	}
	return out
}

// decimalOrZero renders r exactly; "0" for nil, as in a Result built without Run.
func decimalOrZero(r *big.Rat) string {
	if r == nil {
		return "0"
	}
	return pricing.Decimal(r)
}

// timestamp renders t as RFC 3339 in UTC, keeping sub-second precision; nil for the zero time.
func timestamp(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}
