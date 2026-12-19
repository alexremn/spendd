// Package reconcile compares the cost telemetry explains with what a provider billed.
package reconcile

import (
	"bytes"
	"cmp"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Billing export formats.
const (
	FormatAuto      = "auto"
	FormatAnthropic = "anthropic-cost-report"
	FormatAnalytics = "anthropic-analytics-cost"
	FormatCSV       = "csv"
)

// KindTokens marks a token cost of a named model. Only these lines are joined with telemetry.
const KindTokens = "tokens"

// anthropicProvider is the gen_ai.provider.name of everything in an Anthropic cost report.
const anthropicProvider = "anthropic"

// Line is one billed amount.
type Line struct {
	Day      string   // YYYY-MM-DD, UTC
	Provider string   // gen_ai.provider.name value, e.g. "anthropic"
	Model    string   // "" when the cost cannot be attributed to a model
	Kind     string   // KindTokens for token costs with a model; otherwise the provider's cost type
	Cost     *big.Rat // USD
}

// ProviderDay is one provider on one UTC day.
type ProviderDay struct{ Provider, Day string }

// Export is a parsed billing export.
type Export struct {
	Format string
	Lines  []Line
	Days   []string // every day the export covers, including days with no cost; sorted, unique
	// Providers the export covers, normalised and sorted.
	Providers []string
	// Covered lists the provider-days the export speaks for, sorted by day and provider.
	// Telemetry is reconciled only on these, even when the export has no cost line there;
	// Days and Providers alone would also claim pairs the export says nothing about.
	Covered []ProviderDay
	// Incomplete is set when the last page of a paginated export says more pages exist.
	Incomplete bool
	// Warnings about the export that do not stop it from being reconciled.
	Warnings []string
}

// Parse reads a billing export. With FormatAuto a JSON object is read as one of the two
// Anthropic reports and anything else as CSV.
func Parse(data []byte, format string) (*Export, error) {
	// Excel and some editors write a UTF-8 byte order mark: it would hide a JSON object from
	// detection and become part of the first CSV column name.
	data = bytes.TrimPrefix(data, []byte("\uFEFF"))
	if format == FormatAuto {
		format = FormatCSV
		if t := bytes.TrimLeft(data, " \t\r\n"); len(t) > 0 && t[0] == '{' {
			format = FormatAnthropic
			if isAnalytics(data) {
				format = FormatAnalytics
			}
		}
	}
	var exp *Export
	var err error
	switch format {
	case FormatAnthropic:
		exp, err = parseCostReport(data)
	case FormatAnalytics:
		exp, err = parseAnalyticsCost(data)
	case FormatCSV:
		exp, err = parseCSV(data)
	default:
		return nil, fmt.Errorf("unknown billing format %s (want %s, %s, %s or %s)", quote(format), FormatAuto, FormatAnthropic, FormatAnalytics, FormatCSV)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", format, err)
	}
	// An export that covers nothing would silently put all telemetry out of scope.
	if len(exp.Days) == 0 {
		return nil, fmt.Errorf("%s: the export covers no days", format)
	}
	return exp, nil
}

// One page of GET /v1/organizations/cost_report. Unknown fields are ignored: the API adds them.
type costReportPage struct {
	Data    *[]costBucket `json:"data"`
	HasMore bool          `json:"has_more"`
}

type costBucket struct {
	StartingAt string       `json:"starting_at"`
	EndingAt   string       `json:"ending_at"`
	Results    []costResult `json:"results"`
}

type costResult struct {
	Amount   string  `json:"amount"`
	Currency string  `json:"currency"`
	CostType *string `json:"cost_type"`
	Model    *string `json:"model"`
}

func parseCostReport(data []byte) (*Export, error) {
	exp := &Export{Format: FormatAnthropic, Providers: []string{anthropicProvider}}
	seen := map[string]bool{}
	grouped := false
	err := decodePages(data, func(p costReportPage) error {
		if p.Data == nil {
			return errors.New("no \"data\" array; not a cost report response")
		}
		for _, b := range *p.Data {
			g, err := exp.addBucket(b, seen)
			if err != nil {
				return err
			}
			grouped = grouped || g
		}
		exp.Incomplete = p.HasMore
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(exp.Lines) > 0 && !grouped {
		return nil, errors.New("no result has a cost_type: re-export with group_by[]=description, without it costs cannot be matched by model")
	}
	sort.Strings(exp.Days)
	for _, d := range exp.Days {
		exp.Covered = append(exp.Covered, ProviderDay{anthropicProvider, d})
	}
	return exp, nil
}

// decodePages passes each of the concatenated JSON pages in data to add.
func decodePages[T any](data []byte, add func(T) error) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	for n := 1; ; n++ {
		var p T
		err := dec.Decode(&p)
		if errors.Is(err, io.EOF) {
			if n == 1 {
				return errors.New("empty file: no report pages")
			}
			return nil
		}
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			// The decoder's own message names Go types.
			return fmt.Errorf("page %d: %s has the wrong JSON type", n, cmp.Or(typeErr.Field, "the page"))
		}
		var syntaxErr *json.SyntaxError
		if errors.As(err, &syntaxErr) {
			// The decoder's own message quotes the offending character.
			return fmt.Errorf("page %d: invalid JSON at byte %d", n, syntaxErr.Offset)
		}
		if err == nil {
			err = add(p)
		}
		if err != nil {
			return fmt.Errorf("page %d: %w", n, err)
		}
	}
}

// addBucket adds one daily bucket and reports whether any of its results carries a cost type.
func (e *Export) addBucket(b costBucket, seen map[string]bool) (grouped bool, err error) {
	day, err := bucketDay(b.StartingAt, b.EndingAt)
	if err != nil {
		return false, err
	}
	if seen[day] {
		return false, fmt.Errorf("day %s appears in two buckets; overlapping exports would double the bill", day)
	}
	seen[day] = true
	e.Days = append(e.Days, day)
	for i, r := range b.Results {
		l, err := costLine(day, r)
		if err != nil {
			return false, fmt.Errorf("%s result %d: %w", day, i+1, err)
		}
		e.Lines = append(e.Lines, l)
		grouped = grouped || deref(r.CostType) != ""
	}
	return grouped, nil
}

// bucketDay returns the UTC day a bucket covers. Anything but exactly one UTC day cannot be
// joined with telemetry days.
func bucketDay(startingAt, endingAt string) (string, error) {
	start, err := time.Parse(time.RFC3339, startingAt)
	if err != nil {
		return "", fmt.Errorf("bucket starting_at %s is not an RFC 3339 time", quote(startingAt))
	}
	end, err := time.Parse(time.RFC3339, endingAt)
	if err != nil {
		return "", fmt.Errorf("bucket ending_at %s is not an RFC 3339 time", quote(endingAt))
	}
	start = start.UTC()
	midnight := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	if !start.Equal(midnight) || end.Sub(start) != 24*time.Hour {
		return "", fmt.Errorf("bucket %s .. %s is not one UTC day; want daily buckets", quote(startingAt), quote(endingAt))
	}
	return start.Format(time.DateOnly), nil
}

var hundred = big.NewRat(100, 1)

func costLine(day string, r costResult) (Line, error) {
	if r.Currency != "USD" {
		return Line{}, fmt.Errorf("currency %s: only USD is supported", quote(r.Currency))
	}
	cents, err := parseAmount(r.Amount)
	if err != nil {
		return Line{}, err
	}
	// The API reports amounts in cents: "123.45" USD is $1.2345.
	l := Line{Day: day, Provider: anthropicProvider, Cost: cents.Quo(cents, hundred)}
	costType, model := deref(r.CostType), normalize(deref(r.Model))
	switch {
	case costType == "":
		l.Kind = "ungrouped"
	case costType == KindTokens && model != "":
		l.Kind, l.Model = KindTokens, model
	case costType == KindTokens:
		l.Kind = KindTokens + " (no model)"
	default:
		l.Kind = costType
	}
	return l, nil
}

// requiredColumns of spendd's normalised billing CSV; token_type is also allowed and ignored.
var requiredColumns = []string{"date", "provider", "model", "cost_usd"}

// parseCSV reads spendd's normalised billing CSV: a header naming date, provider, model and
// cost_usd (any order and case; token_type is allowed and ignored), then one row per amount.
// Unlike the cost report, which lists every day, a CSV covers only the provider-days it has
// rows for. A row with an empty model and cost_usd 0 is the way to mark a provider's day
// without cost as covered: it puts that provider-day in scope and adds no line.
func parseCSV(data []byte) (*Export, error) {
	r := csv.NewReader(bytes.NewReader(data))
	header, err := r.Read()
	if errors.Is(err, io.EOF) {
		return nil, errors.New("empty file: want a header row date,provider,model,cost_usd[,token_type]")
	}
	if err != nil {
		return nil, err
	}
	col, err := csvHeader(header)
	if err != nil {
		return nil, fmt.Errorf("header: %w", err)
	}
	exp := &Export{Format: FormatCSV}
	covered := map[ProviderDay]bool{}
	repeats := repeatedRows{seen: map[[5]string]bool{}}
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		l, err := csvLine(rec, col)
		if err != nil {
			line, _ := r.FieldPos(0)
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		covered[ProviderDay{l.Provider, l.Day}] = true
		if l.Model != "" || l.Cost.Sign() != 0 {
			exp.Lines = append(exp.Lines, l)
			line, _ := r.FieldPos(0)
			repeats.add(l, rec, col, line)
		}
	}
	if repeats.count > 0 {
		exp.Warnings = append(exp.Warnings, fmt.Sprintf("%d CSV rows are identical to an earlier row (date, provider, model, token_type and cost_usd), the first at line %d: they are summed; check that the export was not concatenated twice", repeats.count, repeats.firstLine))
	}
	if len(covered) == 0 {
		return nil, errors.New("the export covers no days: add a row per day; a row with an empty model and cost_usd 0 covers a day without cost")
	}
	days, providers := map[string]bool{}, map[string]bool{}
	for pd := range covered {
		days[pd.Day], providers[pd.Provider] = true, true
	}
	exp.Days, exp.Providers = slices.Sorted(maps.Keys(days)), slices.Sorted(maps.Keys(providers))
	exp.Covered = slices.SortedFunc(maps.Keys(covered), func(a, b ProviderDay) int {
		return cmp.Or(strings.Compare(a.Day, b.Day), strings.Compare(a.Provider, b.Provider))
	})
	return exp, nil
}

// repeatedRows counts CSV rows identical to an earlier one. They are summed like any other
// rows, since a model can have several on one day, but an export concatenated twice would
// double the bill without them being pointed out.
type repeatedRows struct {
	seen             map[[5]string]bool
	count, firstLine int
}

func (rr *repeatedRows) add(l Line, rec []string, col map[string]int, line int) {
	tokenType := ""
	if i, ok := col["token_type"]; ok {
		tokenType = normalize(rec[i])
	}
	k := [5]string{l.Day, l.Provider, l.Model, tokenType, l.Cost.RatString()}
	if rr.seen[k] {
		rr.count++
		if rr.firstLine == 0 {
			rr.firstLine = line
		}
	}
	rr.seen[k] = true
}

// csvHeader maps column names (case-insensitive, any order) to their index.
func csvHeader(header []string) (map[string]int, error) {
	col := map[string]int{}
	for i, h := range header {
		name := normalize(h)
		if name != "token_type" && !slices.Contains(requiredColumns, name) {
			return nil, fmt.Errorf("unknown column %s (want date, provider, model, cost_usd, optionally token_type)", quote(h))
		}
		if _, dup := col[name]; dup {
			return nil, fmt.Errorf("column %s appears twice", quote(name))
		}
		col[name] = i
	}
	for _, name := range requiredColumns {
		if _, ok := col[name]; !ok {
			return nil, fmt.Errorf("missing required column %q", name)
		}
	}
	return col, nil
}

func csvLine(rec []string, col map[string]int) (Line, error) {
	field := func(name string) string { return strings.TrimSpace(rec[col[name]]) }
	day := field("date")
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return Line{}, fmt.Errorf("date %s is not YYYY-MM-DD", quote(day))
	}
	provider := normalize(field("provider"))
	if provider == "" {
		return Line{}, errors.New("provider is empty")
	}
	cost, err := parseAmount(field("cost_usd"))
	if err != nil {
		return Line{}, fmt.Errorf("cost_usd: %w", err)
	}
	l := Line{Day: day, Provider: provider, Kind: "other", Cost: cost}
	if m := normalize(field("model")); m != "" {
		l.Model, l.Kind = m, KindTokens
	}
	return l, nil
}

var amountPattern = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

// parseAmount parses a plain decimal exactly. Unlike prices, billed amounts may be negative:
// credits.
func parseAmount(s string) (*big.Rat, error) {
	if !amountPattern.MatchString(s) {
		return nil, fmt.Errorf("amount %s is not a plain decimal", quote(s))
	}
	r, _ := new(big.Rat).SetString(s) // the pattern guarantees a valid decimal
	return r, nil
}

// quote renders an untrusted value for an error message: escaped and bounded.
func quote(s string) string {
	const limit = 40
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strconv.Quote(s)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func normalize(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
