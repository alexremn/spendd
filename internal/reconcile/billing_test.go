package reconcile

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexremn/spendd/internal/pricing"
)

// page builds one cost report page from buckets.
func page(buckets ...string) string {
	return fmt.Sprintf(`{"data":[%s],"has_more":false,"next_page":null}`, strings.Join(buckets, ","))
}

// bucket builds one daily bucket starting at UTC midnight of day.
func bucket(day string, results ...string) string {
	start, _ := time.Parse(time.DateOnly, day)
	return fmt.Sprintf(`{"starting_at":%q,"ending_at":%q,"results":[%s]}`,
		start.Format(time.RFC3339), start.AddDate(0, 0, 1).Format(time.RFC3339), strings.Join(results, ","))
}

// tok is a token cost result in cents.
func tok(model, cents string) string {
	return fmt.Sprintf(`{"amount":%q,"currency":"USD","cost_type":"tokens","model":%q,"token_type":"output_tokens","description":"d","workspace_id":"w"}`, cents, model)
}

// fee is a non-token cost result in cents.
func fee(costType, cents string) string {
	return fmt.Sprintf(`{"amount":%q,"currency":"USD","cost_type":%q,"model":null,"token_type":null}`, cents, costType)
}

// lines renders lines as "day provider model kind cost" for comparison.
func lines(ls []Line) []string {
	out := make([]string, 0, len(ls))
	for _, l := range ls {
		out = append(out, fmt.Sprintf("%s %s %s %s %s", l.Day, l.Provider, l.Model, l.Kind, pricing.Decimal(l.Cost)))
	}
	return out
}

func TestParseCostReport(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantLines []string
		wantDays  []string
	}{
		{
			name:      "cents become exact USD",
			input:     page(bucket("2026-11-10", tok("claude-sonnet-5-5", "123.45"), tok("claude-sonnet-5-5", "0.00001"))),
			wantLines: []string{"2026-11-10 anthropic claude-sonnet-5-5 tokens 1.2345", "2026-11-10 anthropic claude-sonnet-5-5 tokens 0.0000001"},
			wantDays:  []string{"2026-11-10"},
		},
		{
			name:      "negative credit amounts are kept",
			input:     page(bucket("2026-11-10", tok("claude-sonnet-5-5", "-250"))),
			wantLines: []string{"2026-11-10 anthropic claude-sonnet-5-5 tokens -2.5"},
			wantDays:  []string{"2026-11-10"},
		},
		{
			name:      "model is trimmed and lowercased",
			input:     page(bucket("2026-11-10", tok(" Claude-Sonnet-5-5 ", "1"))),
			wantLines: []string{"2026-11-10 anthropic claude-sonnet-5-5 tokens 0.01"},
			wantDays:  []string{"2026-11-10"},
		},
		{
			name:  "non-token costs keep their cost type and no model",
			input: page(bucket("2026-11-10", fee("web_search", "3"), fee("code_execution", "4"), fee("session_usage", "5"))),
			wantLines: []string{
				"2026-11-10 anthropic  web_search 0.03",
				"2026-11-10 anthropic  code_execution 0.04",
				"2026-11-10 anthropic  session_usage 0.05",
			},
			wantDays: []string{"2026-11-10"},
		},
		{
			name: "token cost without a model and result without cost type are not token-attributable",
			input: page(bucket("2026-11-10",
				tok("claude-haiku-5-5", "1"),
				`{"amount":"2","currency":"USD","cost_type":"tokens","model":null}`,
				`{"amount":"3","currency":"USD","cost_type":null,"model":null}`)),
			wantLines: []string{
				"2026-11-10 anthropic claude-haiku-5-5 tokens 0.01",
				"2026-11-10 anthropic  tokens (no model) 0.02",
				"2026-11-10 anthropic  ungrouped 0.03",
			},
			wantDays: []string{"2026-11-10"},
		},
		{
			name:      "days without cost are kept",
			input:     page(bucket("2026-11-10", tok("claude-haiku-5-5", "1")), bucket("2026-11-11"), `{"starting_at":"2026-11-12T00:00:00Z","ending_at":"2026-11-13T00:00:00Z","results":null}`),
			wantLines: []string{"2026-11-10 anthropic claude-haiku-5-5 tokens 0.01"},
			wantDays:  []string{"2026-11-10", "2026-11-11", "2026-11-12"},
		},
		{
			name:      "concatenated pages are read in order and days sorted",
			input:     page(bucket("2026-11-12", tok("claude-opus-5-5", "7"))) + "\n" + page(bucket("2026-11-10", tok("claude-haiku-5-5", "1"))),
			wantLines: []string{"2026-11-12 anthropic claude-opus-5-5 tokens 0.07", "2026-11-10 anthropic claude-haiku-5-5 tokens 0.01"},
			wantDays:  []string{"2026-11-10", "2026-11-12"},
		},
		{
			name:      "an offset timestamp at UTC midnight is accepted",
			input:     `{"data":[{"starting_at":"2026-11-10T01:00:00+01:00","ending_at":"2026-11-11T01:00:00+01:00","results":[` + tok("claude-haiku-5-5", "1") + `]}]}`,
			wantLines: []string{"2026-11-10 anthropic claude-haiku-5-5 tokens 0.01"},
			wantDays:  []string{"2026-11-10"},
		},
		{
			name:     "an export whose days have no cost still covers them",
			input:    page(bucket("2026-11-10"), bucket("2026-11-11")),
			wantDays: []string{"2026-11-10", "2026-11-11"},
		},
		{
			name:      "unknown fields are ignored",
			input:     `{"data":[{"starting_at":"2026-11-10T00:00:00Z","ending_at":"2026-11-11T00:00:00Z","new_field":1,"results":[{"amount":"1","currency":"USD","cost_type":"tokens","model":"m","future":{"x":[1]}}]}],"extra":true}`,
			wantLines: []string{"2026-11-10 anthropic m tokens 0.01"},
			wantDays:  []string{"2026-11-10"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, err := Parse([]byte(tt.input), FormatAnthropic)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if exp.Format != FormatAnthropic {
				t.Errorf("Format = %q, want %q", exp.Format, FormatAnthropic)
			}
			if want := []string{"anthropic"}; !slices.Equal(exp.Providers, want) {
				t.Errorf("providers = %q, want %q", exp.Providers, want)
			}
			if got := lines(exp.Lines); !slices.Equal(got, tt.wantLines) {
				t.Errorf("lines:\n got %q\nwant %q", got, tt.wantLines)
			}
			if !slices.Equal(exp.Days, tt.wantDays) {
				t.Errorf("days = %q, want %q", exp.Days, tt.wantDays)
			}
		})
	}
}

func TestParseCSV(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		wantLines     []string
		wantDays      []string
		wantProviders []string
	}{
		{
			name:          "standard header",
			input:         "date,provider,model,cost_usd,token_type\n2026-11-10,anthropic,claude-sonnet-5-5,0.2,output_tokens\n",
			wantLines:     []string{"2026-11-10 anthropic claude-sonnet-5-5 tokens 0.2"},
			wantDays:      []string{"2026-11-10"},
			wantProviders: []string{"anthropic"},
		},
		{
			name:          "header is case-insensitive in any order and token_type is optional",
			input:         "Cost_USD, MODEL ,Provider,DATE\n1.5,GPT-6.1-Sol,OpenAI,2026-11-11\n",
			wantLines:     []string{"2026-11-11 openai gpt-6.1-sol tokens 1.5"},
			wantDays:      []string{"2026-11-11"},
			wantProviders: []string{"openai"},
		},
		{
			name:          "a UTF-8 byte order mark before the header is ignored",
			input:         "\uFEFFdate,provider,model,cost_usd\n2026-11-10,anthropic,m,1\n",
			wantLines:     []string{"2026-11-10 anthropic m tokens 1"},
			wantDays:      []string{"2026-11-10"},
			wantProviders: []string{"anthropic"},
		},
		{
			name:          "empty model is not token-attributable",
			input:         "date,provider,model,cost_usd\n2026-11-10,anthropic,,0.03\n",
			wantLines:     []string{"2026-11-10 anthropic  other 0.03"},
			wantDays:      []string{"2026-11-10"},
			wantProviders: []string{"anthropic"},
		},
		{
			name:          "a zero-cost row without a model covers its day and provider but adds no line",
			input:         "date,provider,model,cost_usd\n2026-11-10,anthropic,m,1\n2026-11-11,anthropic,,0\n2026-11-12,OpenAI,,0.00\n",
			wantLines:     []string{"2026-11-10 anthropic m tokens 1"},
			wantDays:      []string{"2026-11-10", "2026-11-11", "2026-11-12"},
			wantProviders: []string{"anthropic", "openai"},
		},
		{
			name:          "a zero-cost row with a model is kept",
			input:         "date,provider,model,cost_usd\n2026-11-10,anthropic,m,0\n",
			wantLines:     []string{"2026-11-10 anthropic m tokens 0"},
			wantDays:      []string{"2026-11-10"},
			wantProviders: []string{"anthropic"},
		},
		{
			name:          "negative credits and distinct sorted days",
			input:         "date,provider,model,cost_usd\n2026-11-12,anthropic,m,-1.25\n2026-11-10,anthropic,m,2\n2026-11-12,anthropic,m,1\n",
			wantLines:     []string{"2026-11-12 anthropic m tokens -1.25", "2026-11-10 anthropic m tokens 2", "2026-11-12 anthropic m tokens 1"},
			wantDays:      []string{"2026-11-10", "2026-11-12"},
			wantProviders: []string{"anthropic"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, err := Parse([]byte(tt.input), FormatCSV)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if got := lines(exp.Lines); !slices.Equal(got, tt.wantLines) {
				t.Errorf("lines:\n got %q\nwant %q", got, tt.wantLines)
			}
			if !slices.Equal(exp.Days, tt.wantDays) {
				t.Errorf("days = %q, want %q", exp.Days, tt.wantDays)
			}
			if !slices.Equal(exp.Providers, tt.wantProviders) {
				t.Errorf("providers = %q, want %q", exp.Providers, tt.wantProviders)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	const header = "date,provider,model,cost_usd\n"
	ok := tok("claude-sonnet-5-5", "1")
	tests := []struct {
		name    string
		format  string
		input   string
		wantErr string
	}{
		{"unknown format", "xlsx", "", `unknown billing format "xlsx"`},
		{"cost report: non-USD currency", FormatAnthropic, page(bucket("2026-11-10", `{"amount":"1","currency":"EUR","cost_type":"tokens","model":"m"}`)), `2026-11-10 result 1: currency "EUR": only USD`},
		{"cost report: missing currency", FormatAnthropic, page(bucket("2026-11-10", `{"amount":"1","cost_type":"tokens","model":"m"}`)), `currency "": only USD`},
		{"cost report: hourly bucket", FormatAnthropic, page(`{"starting_at":"2026-11-10T00:00:00Z","ending_at":"2026-11-10T01:00:00Z","results":[]}`), "is not one UTC day"},
		{"cost report: bucket not at UTC midnight", FormatAnthropic, page(`{"starting_at":"2026-11-10T06:00:00Z","ending_at":"2026-11-11T06:00:00Z","results":[]}`), "is not one UTC day"},
		{"cost report: bad starting_at", FormatAnthropic, page(`{"starting_at":"2026-11-10","ending_at":"2026-11-11T00:00:00Z","results":[]}`), `starting_at "2026-11-10" is not an RFC 3339 time`},
		{"cost report: bad ending_at", FormatAnthropic, page(`{"starting_at":"2026-11-10T00:00:00Z","results":[]}`), `ending_at "" is not an RFC 3339 time`},
		{"cost report: duplicate day in one page", FormatAnthropic, page(bucket("2026-11-10", ok), bucket("2026-11-10", ok)), "day 2026-11-10 appears in two buckets"},
		{"cost report: duplicate day across pages", FormatAnthropic, page(bucket("2026-11-10", ok)) + page(bucket("2026-11-10", ok)), "page 2: day 2026-11-10 appears in two buckets"},
		{"cost report: exponent amount", FormatAnthropic, page(bucket("2026-11-10", tok("m", "1e3"))), `amount "1e3" is not a plain decimal`},
		{"cost report: empty amount", FormatAnthropic, page(bucket("2026-11-10", tok("m", ""))), `amount "" is not a plain decimal`},
		{"cost report: trailing dot amount", FormatAnthropic, page(bucket("2026-11-10", tok("m", "1."))), `amount "1." is not a plain decimal`},
		{"cost report: numeric amount", FormatAnthropic, page(bucket("2026-11-10", `{"amount":1,"currency":"USD","cost_type":"tokens","model":"m"}`)), "page 1: data.0.results.0.amount has the wrong JSON type"},
		{"cost report: long values are cut in errors", FormatAnthropic, page(bucket("2026-11-10", tok("m", strings.Repeat("9", 100)+"x"))), `"` + strings.Repeat("9", 40) + `..."`},
		{"cost report: not grouped by description", FormatAnthropic, page(bucket("2026-11-10", `{"amount":"1","currency":"USD","cost_type":null,"model":null,"token_type":null}`)), "re-export with group_by[]=description"},
		{"cost report: missing data", FormatAnthropic, `{"has_more":false}`, `page 1: no "data" array`},
		{"cost report: null data", FormatAnthropic, `{"data":null}`, `page 1: no "data" array`},
		{"cost report: no buckets", FormatAnthropic, `{"data":[]}`, "the export covers no days"},
		{"cost report: truncated JSON", FormatAnthropic, `{"data":[`, "page 1: unexpected EOF"},
		{"cost report: trailing garbage", FormatAnthropic, page(bucket("2026-11-10", ok)) + " oops", "page 2: invalid JSON at byte"},
		{"cost report: empty file", FormatAnthropic, " \n", "empty file"},
		{"csv: unknown column", FormatCSV, "date,provider,model,cost_usd,team\n", `header: unknown column "team"`},
		{"csv: missing required column", FormatCSV, "date,provider,cost_usd\n2026-11-10,anthropic,1\n", `header: missing required column "model"`},
		{"csv: duplicate column", FormatCSV, "date,provider,model,cost_usd,Date\n", `header: column "date" appears twice`},
		{"csv: impossible date", FormatCSV, header + "2026-11-10,anthropic,m,1\n2026-11-31,anthropic,m,1\n", `line 3: date "2026-11-31" is not YYYY-MM-DD`},
		{"csv: wrong date layout", FormatCSV, header + "11/10/2026,anthropic,m,1\n", `line 2: date "11/10/2026" is not YYYY-MM-DD`},
		{"csv: empty provider", FormatCSV, header + "2026-11-10, ,m,1\n", "line 2: provider is empty"},
		{"csv: bad cost", FormatCSV, header + "2026-11-10,anthropic,m,$1.00\n", `line 2: cost_usd: amount "$1.00" is not a plain decimal`},
		{"csv: wrong number of fields", FormatCSV, header + "2026-11-10,anthropic,m\n", "record on line 2: wrong number of fields"},
		{"csv: empty file", FormatCSV, "", "csv: empty file"},
		{"csv: header only", FormatCSV, header, "csv: the export covers no days: add a row per day; a row with an empty model and cost_usd 0 covers a day without cost"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, err := Parse([]byte(tt.input), tt.format)
			if err == nil {
				t.Fatalf("Parse succeeded with %d lines, want error containing %q", len(exp.Lines), tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseAutoDetectsFormat(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"JSON object", page(bucket("2026-11-10", tok("m", "1"))), FormatAnthropic},
		{"JSON object after whitespace", " \r\n\t" + page(bucket("2026-11-10", tok("m", "1"))), FormatAnthropic},
		{"CSV", "date,provider,model,cost_usd\n2026-11-10,anthropic,m,1\n", FormatCSV},
		{"JSON object after a byte order mark", "\uFEFF" + page(bucket("2026-11-10", tok("m", "1"))), FormatAnthropic},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, err := Parse([]byte(tt.input), FormatAuto)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if exp.Format != tt.want {
				t.Errorf("Format = %q, want %q", exp.Format, tt.want)
			}
		})
	}
}

// The demo bill exists in both formats. The CSV has no cost-type column (web search becomes
// "other") and only lists days with rows, so token lines and amounts must agree, not kinds
// of other costs or empty days.
func TestDemoFixturesAgree(t *testing.T) {
	report := parseFile(t, "../../testdata/demo/anthropic_cost_report.json")
	normalised := parseFile(t, "../../testdata/demo/billing.csv")

	tokenLines := func(e *Export) []string {
		var out []Line
		for _, l := range e.Lines {
			if l.Kind == KindTokens {
				out = append(out, l)
			}
		}
		return lines(out)
	}
	if a, b := tokenLines(report), tokenLines(normalised); !slices.Equal(a, b) || len(a) != 9 {
		t.Errorf("token lines differ:\ncost report %q\ncsv         %q", a, b)
	}
	if got, want := report.Days, []string{"2026-11-10", "2026-11-11"}; !slices.Equal(got, want) {
		t.Errorf("cost report days = %q, want %q", got, want)
	}
	if got, want := normalised.Days, []string{"2026-11-10"}; !slices.Equal(got, want) {
		t.Errorf("csv days = %q, want %q", got, want)
	}
	if a, b := lines(report.Lines)[9], lines(normalised.Lines)[9]; a != "2026-11-10 anthropic  web_search 0.03" || b != "2026-11-10 anthropic  other 0.03" {
		t.Errorf("non-token lines = %q and %q", a, b)
	}
}

func parseFile(t *testing.T, path string) *Export {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Parse(data, FormatAuto)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return exp
}

func TestParseCostReportFlagsIncompleteExport(t *testing.T) {
	const bucket = `{"starting_at":"2026-11-10T00:00:00Z","ending_at":"2026-11-11T00:00:00Z","results":[]}`
	const next = `{"starting_at":"2026-11-11T00:00:00Z","ending_at":"2026-11-12T00:00:00Z","results":[]}`
	tests := []struct {
		name string
		doc  string
		want bool
	}{
		{"single complete page", `{"data":[` + bucket + `],"has_more":false,"next_page":null}`, false},
		{"has_more absent", `{"data":[` + bucket + `]}`, false},
		{"last page says more exist", `{"data":[` + bucket + `],"has_more":true,"next_page":"page_x"}`, true},
		{"all pages concatenated", `{"data":[` + bucket + `],"has_more":true}` + "\n" + `{"data":[` + next + `],"has_more":false}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, err := Parse([]byte(tt.doc), FormatAnthropic)
			if err != nil {
				t.Fatal(err)
			}
			if exp.Incomplete != tt.want {
				t.Errorf("Incomplete = %v, want %v", exp.Incomplete, tt.want)
			}
		})
	}
}

func TestParseCovered(t *testing.T) {
	tests := []struct {
		name, format, input string
		want                []ProviderDay
	}{
		{
			name:   "cost report covers anthropic on every bucket day",
			format: FormatAnthropic,
			input:  page(bucket("2026-11-11"), bucket("2026-11-10", tok("m", "1"))),
			want:   []ProviderDay{{"anthropic", "2026-11-10"}, {"anthropic", "2026-11-11"}},
		},
		{
			name:   "csv covers exactly the provider-days with rows, zero-cost rows included",
			format: FormatCSV,
			input:  "date,provider,model,cost_usd\n2026-11-13,OpenAI,gpt,2\n2026-11-12,anthropic,m,1\n2026-11-13,anthropic,,0\n2026-11-12,anthropic,m,3\n",
			want:   []ProviderDay{{"anthropic", "2026-11-12"}, {"anthropic", "2026-11-13"}, {"openai", "2026-11-13"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, err := Parse([]byte(tt.input), tt.format)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(exp.Covered, tt.want) {
				t.Errorf("covered = %v, want %v", exp.Covered, tt.want)
			}
		})
	}
}

func TestParseCostReportErrorsDoNotNameGoTypes(t *testing.T) {
	for _, input := range []string{
		page(bucket("2026-11-10", `{"amount":1,"currency":"USD","cost_type":"tokens","model":"m"}`)),
		`[]`,
		`{"data":[{"starting_at":1}]}`,
	} {
		_, err := Parse([]byte(input), FormatAnthropic)
		if err == nil || strings.Contains(err.Error(), "Go ") || strings.Contains(err.Error(), "costReportPage") {
			t.Errorf("Parse(%s): err = %v, want a message without Go types", input, err)
		}
	}
}

func TestParseCostReportSyntaxErrorGivesOnlyTheOffset(t *testing.T) {
	_, err := Parse([]byte(`{"data": Zq}`), FormatAnthropic)

	if err == nil || strings.Contains(err.Error(), "'Z'") || !strings.Contains(err.Error(), "byte 10") {
		t.Errorf("err = %v, want the byte offset and no input", err)
	}
}

// Identical rows are summed, as several rows per model and day can be legitimate, but they
// are counted in a warning: an export concatenated twice doubles the bill.
func TestParseCSVWarnsAboutIdenticalRows(t *testing.T) {
	const header = "date,provider,model,cost_usd,token_type\n"
	tests := []struct {
		name, input, want string
	}{
		{"no repeats", header + "2026-11-10,anthropic,m,1,input\n2026-11-10,anthropic,m,1,output\n2026-11-10,anthropic,m,2,input\n2026-11-10,anthropic,,0,\n2026-11-10,anthropic,,0,\n", ""},
		{"repeats", header + "2026-11-10,anthropic,m,1,input\n2026-11-10,anthropic,m,1,output\n2026-11-10,Anthropic,M,1.0,input\n2026-11-10,anthropic,m,1,input\n",
			"2 CSV rows are identical to an earlier row (date, provider, model, token_type and cost_usd), the first at line 4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, err := Parse([]byte(tt.input), FormatCSV)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(exp.Warnings, "\n")
			if tt.want == "" && got != "" || !strings.Contains(got, tt.want) {
				t.Errorf("warnings = %q, want %q", exp.Warnings, tt.want)
			}
			if n := len(exp.Lines); tt.want != "" && n != 4 {
				t.Errorf("%d lines, want all 4 kept", n)
			}
		})
	}
}
