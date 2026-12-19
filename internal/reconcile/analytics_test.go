package reconcile

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// costPage builds one page of the analytics cost API whose data runs to refreshed.
func costPage(refreshed string, rows ...string) string {
	return fmt.Sprintf(`{"data":[%s],"has_more":false,"next_page":null,"data_refreshed_at":%q}`, strings.Join(rows, ","), refreshed)
}

const longAfter = "2026-12-01T00:00:00Z"

// costRow is one daily row; group is the inside of its group object, amounts are cents.
func costRow(day, group, amount, list string) string {
	start, _ := time.Parse(time.DateOnly, day)
	return fmt.Sprintf(`{"starting_at":%q,"ending_at":%q,"group":{%s},"cost":{"currency":"USD","amount":%q,"list_amount":%q,"requests":null}}`,
		start.Format(time.RFC3339), start.AddDate(0, 0, 1).Format(time.RFC3339), group, amount, list)
}

func tokenGroup(model, tokenType string) string {
	return fmt.Sprintf(`"model":%q,"cost_type":"tokens","token_type":%q,"workspace_id":"w"`, model, tokenType)
}

func parseAnalytics(t *testing.T, input string) *Export {
	t.Helper()
	exp, err := Parse([]byte(input), FormatAnalytics)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return exp
}

func TestParseAnalyticsCost(t *testing.T) {
	exp := parseAnalytics(t, costPage(longAfter,
		costRow("2026-11-11", tokenGroup("claude-sonnet-5-5", "output_tokens"), "123.450000", "123.450000"),
		costRow("2026-11-10", tokenGroup(" Claude-Haiku-5-5 ", "uncached_input_tokens"), "0.000010", "0.000010"),
		costRow("2026-11-10", tokenGroup("claude-haiku-5-5", "output_tokens"), "-250.000000", "-250.000000"),
		costRow("2026-11-10", `"model":"claude-haiku-5-5","cost_type":"web_search","token_type":null`, "3.000000", "3.000000"),
		costRow("2026-11-10", `"model":"claude-haiku-5-5","cost_type":"code_execution","token_type":null`, "0.000000", "0.000000"),
		costRow("2026-11-12", tokenGroup("claude-haiku-5-5", "output_tokens"), "0.000000", "0.000000"),
	))

	want := []string{
		"2026-11-11 anthropic claude-sonnet-5-5 tokens 1.2345",
		"2026-11-10 anthropic claude-haiku-5-5 tokens 0.0000001",
		"2026-11-10 anthropic claude-haiku-5-5 tokens -2.5",
		"2026-11-10 anthropic  web_search 0.03",
	}
	if got := lines(exp.Lines); !slices.Equal(got, want) {
		t.Errorf("lines (zero amounts add none):\n got %q\nwant %q", got, want)
	}
	// Only days with rows are covered: the response says nothing about the others.
	if want := []ProviderDay{{"anthropic", "2026-11-10"}, {"anthropic", "2026-11-11"}, {"anthropic", "2026-11-12"}}; !slices.Equal(exp.Covered, want) {
		t.Errorf("covered = %v, want %v", exp.Covered, want)
	}
	if exp.Format != FormatAnalytics || exp.Incomplete || len(exp.Warnings) != 0 {
		t.Errorf("format %q, incomplete %v, warnings %q", exp.Format, exp.Incomplete, exp.Warnings)
	}
}

func TestParseAnalyticsCostPages(t *testing.T) {
	first := strings.Replace(costPage(longAfter, costRow("2026-11-10", tokenGroup("m", "output_tokens"), "1", "1")), `"has_more":false`, `"has_more":true`, 1)
	second := costPage(longAfter, costRow("2026-11-10", tokenGroup("m", "uncached_input_tokens"), "2", "2"))

	if exp := parseAnalytics(t, first+"\n"+second); exp.Incomplete || len(exp.Lines) != 2 {
		t.Errorf("all pages: incomplete %v with %d lines, want complete with 2", exp.Incomplete, len(exp.Lines))
	}
	if exp := parseAnalytics(t, first); !exp.Incomplete {
		t.Error("a first page alone is not flagged as incomplete")
	}
}

func TestParseAnalyticsCostWarnings(t *testing.T) {
	row := costRow("2026-11-10", tokenGroup("m", "output_tokens"), "100", "100")
	tests := []struct {
		name, input, want string
	}{
		{"billed at list price, data a day past the last day", costPage("2026-11-12T00:00:00Z", row), ""},
		{"a discount", costPage(longAfter, costRow("2026-11-10", tokenGroup("m", "output_tokens"), "80", "100")),
			"the bill charges $0.8 for tokens that cost $1 at list price; attributed cost is at list price, so compare it with the list figure"},
		{"non-token discounts do not count", costPage(longAfter, row, costRow("2026-11-10", `"model":"m","cost_type":"web_search"`, "1", "2")), ""},
		{"no list price", costPage(longAfter, strings.Replace(row, `"list_amount":"100"`, `"list_amount":null`, 1)), ""},
		{"data ends before the last day does", costPage("2026-11-10T19:02:05Z", row),
			"the bill's data runs to 2026-11-10T19:02:05Z and calls can take 24 hours to appear in it: the cost of 2026-11-10 may still grow"},
		{"the last day has only just ended", costPage("2026-11-11T03:00:00Z", row),
			"the bill's data runs to 2026-11-11T03:00:00Z and calls can take 24 hours to appear in it: the cost of 2026-11-10 may still grow"},
		{"no refresh time", strings.Replace(costPage("", row), `"data_refreshed_at":""`, `"data_refreshed_at":null`, 1), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := strings.Join(parseAnalytics(t, tt.input).Warnings, "\n")
			if got != tt.want {
				t.Errorf("warnings:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestParseAnalyticsCostErrors(t *testing.T) {
	ok := costRow("2026-11-10", tokenGroup("m", "output_tokens"), "1", "1")
	tests := []struct {
		name, input, want string
	}{
		{"not daily", costPage(longAfter, strings.Replace(ok, `"ending_at":"2026-11-11T`, `"ending_at":"2026-11-12T`, 1)), "is not one UTC day"},
		{"the same row twice", costPage(longAfter, ok) + costPage(longAfter, ok), "page 2: row 1: 2026-11-10 has this group twice"},
		{"non-USD", costPage(longAfter, strings.Replace(ok, "USD", "EUR", 1)), `row 1: currency "EUR": only USD`},
		{"bad amount", costPage(longAfter, costRow("2026-11-10", tokenGroup("m", "output_tokens"), "1e3", "1")), `row 1: amount "1e3" is not a plain decimal`},
		{"bad list amount", costPage(longAfter, costRow("2026-11-10", tokenGroup("m", "output_tokens"), "1", "x")), `row 1: list_amount: amount "x" is not a plain decimal`},
		{"not grouped by cost type", costPage(longAfter, costRow("2026-11-10", `"model":"m","cost_type":null`, "1", "1")), "re-export with group_by[]=model and group_by[]=cost_type"},
		{"not grouped by model", costPage(longAfter, costRow("2026-11-10", `"model":null,"cost_type":"tokens"`, "1", "1")), "re-export with group_by[]=model and group_by[]=cost_type"},
		{"bad refresh time", costPage("yesterday", ok), `data_refreshed_at "yesterday" is not an RFC 3339 time`},
		{"no rows", costPage(longAfter), "the export covers no days"},
		{"missing data", `{"data_refreshed_at":null}`, `page 1: no "data" array`},
		{"a cost report", page(bucket("2026-11-10", tok("m", "1"))), "page 1: row 1: no cost; not an analytics cost response"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.input), FormatAnalytics)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

// Both reports are JSON objects with a data array; only the analytics one says how fresh it is.
func TestParseAutoTellsTheAnthropicReportsApart(t *testing.T) {
	row := costRow("2026-11-10", tokenGroup("m", "output_tokens"), "1", "1")
	for input, want := range map[string]string{
		costPage(longAfter, row):                          FormatAnalytics,
		`{"data":[` + row + `],"data_refreshed_at":null}`: FormatAnalytics,
		page(bucket("2026-11-10", tok("m", "1"))):         FormatAnthropic,
	} {
		exp, err := Parse([]byte(input), FormatAuto)
		if err != nil {
			t.Errorf("Parse(%s): %v", input, err)
		} else if exp.Format != want {
			t.Errorf("Parse(%s): format %q, want %q", input, exp.Format, want)
		}
	}
}

// The same demo bill in both Anthropic formats gives the same lines.
func TestDemoAnalyticsFixtureAgrees(t *testing.T) {
	report := parseFile(t, "../../testdata/demo/anthropic_cost_report.json")
	analytics := parseFile(t, "../../testdata/demo/anthropic_analytics_cost.json")
	if a, b := lines(report.Lines), lines(analytics.Lines); !slices.Equal(a, b) {
		t.Errorf("lines differ:\ncost report %q\nanalytics   %q", a, b)
	}
}
