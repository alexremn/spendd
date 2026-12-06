package cli

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alexremn/spendd/internal/output"
	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

const (
	demoTracesFile  = "../../testdata/demo/traces.jsonl"
	demoTeamsFile   = "../../testdata/demo/teams.yaml"
	demoMetricsFile = "../../testdata/demo/metrics.jsonl"
	otlpFixtureDir  = "../../testdata/otlp"
	contentCanary   = "CANARY-PROMPT-DO-NOT-LEAK"
)

var formats = []string{"table", "json", "focus-csv"}

// runSpendd runs the command line in-process.
func runSpendd(t *testing.T, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = Run(args, strings.NewReader(stdin), &out, &errOut, "test")
	return code, out.String(), errOut.String()
}

// analyzeOK runs "spendd analyze args..." and fails the test unless it succeeds with
// nothing on stderr but warnings (focus-csv has no other place for them).
func analyzeOK(t *testing.T, args ...string) string {
	t.Helper()
	code, stdout, stderr := runSpendd(t, "", append([]string{"analyze"}, args...)...)
	onlyWarnings := true
	for _, l := range strings.Split(strings.TrimSuffix(stderr, "\n"), "\n") {
		onlyWarnings = onlyWarnings && (stderr == "" || strings.HasPrefix(l, "spendd: warning: "))
	}
	if code != exitOK || !onlyWarnings {
		t.Fatalf("analyze %v: exit %d, stderr:\n%s", args, code, stderr)
	}
	return stdout
}

func fixturePath(name string) string { return filepath.Join(otlpFixtureDir, name+".jsonl") }

// otlpFixtures returns every synthetic fixture, so a new one is covered without being listed.
func otlpFixtures(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(otlpFixtureDir, "*.jsonl"))
	if err != nil || len(paths) < 6 {
		t.Fatalf("want at least 6 fixtures in %s, got %d (%v)", otlpFixtureDir, len(paths), err)
	}
	return paths
}

func TestGoldenAnalyze(t *testing.T) {
	type goldenCase struct {
		name string
		args []string
	}
	cases := []goldenCase{
		{"demo_table.txt", []string{"--teams", demoTeamsFile, demoTracesFile}},
		{"demo.json", []string{"--teams", demoTeamsFile, "--format", "json", demoTracesFile}},
		{"demo_focus.csv", []string{"--teams", demoTeamsFile, "--format", "focus-csv", demoTracesFile}},
		{"demo_by_team.txt", []string{"--teams", demoTeamsFile, "--group-by", "team", demoTracesFile}},
		{"demo_by_day_provider_model.txt", []string{"--teams", demoTeamsFile, "--group-by", "day,provider,model", demoTracesFile}},
		{"demo_without_teams.txt", []string{demoTracesFile}},
		{"demo_with_metrics_table.txt", []string{"--teams", demoTeamsFile, demoTracesFile, demoMetricsFile}},
		{"demo_with_metrics.json", []string{"--teams", demoTeamsFile, "--format", "json", demoTracesFile, demoMetricsFile}},
		{"demo_count_from_metrics.txt", []string{"--teams", demoTeamsFile, "--count-from", "metrics", demoTracesFile, demoMetricsFile}},
		{"demo_count_from_spans.txt", []string{"--teams", demoTeamsFile, "--count-from", "spans", demoTracesFile, demoMetricsFile}},
	}
	for _, path := range otlpFixtures(t) {
		name := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		cases = append(cases,
			goldenCase{name + ".txt", []string{path}},
			goldenCase{name + ".json", []string{"--format", "json", path}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			golden(t, tc.name, []byte(analyzeOK(t, tc.args...)))
		})
	}
}

func TestCommandLine(t *testing.T) {
	prices, err := pricing.Default()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout []string
		wantStderr []string
	}{
		{"no arguments", nil, exitUsage, nil, []string{"Usage:"}},
		{"help", []string{"help"}, exitOK, []string{"Usage:", "spendd analyze"}, nil},
		{"--help", []string{"--help"}, exitOK, []string{"Usage:"}, nil},
		{"unknown command", []string{"frobnicate"}, exitUsage, nil, []string{`unknown command "frobnicate"`, "Usage:"}},
		{"version", []string{"version"}, exitOK, []string{
			"spendd test", source.SemconvRef, source.SemconvSchemaURL, "table " + prices.Version, "v" + output.FocusVersion,
		}, nil},
		{"analyze without a file", []string{"analyze"}, exitUsage, nil, []string{"needs at least one FILE"}},
		{"nonexistent file", []string{"analyze", "testdata/does-not-exist.jsonl"}, exitError, nil, []string{"does-not-exist.jsonl"}},
		{"bad --format", []string{"analyze", "--format", "xml", demoTracesFile}, exitUsage, nil, []string{"--format", `"xml"`}},
		{"bad --group-by", []string{"analyze", "--group-by", "team,colour", demoTracesFile}, exitUsage, nil, []string{`"colour"`}},
		{"bad --count-from", []string{"analyze", "--count-from", "logs", demoTracesFile}, exitUsage, nil, []string{"--count-from", `"logs"`}},
		{"bad --source", []string{"analyze", "--source", "kafka", demoTracesFile}, exitUsage, nil, []string{"--source", `"kafka"`}},
		{"unknown flag", []string{"analyze", "--frobnicate", demoTracesFile}, exitUsage, nil, []string{"frobnicate"}},
		{"analyze -h", []string{"analyze", "-h"}, exitOK, nil, []string{"Usage: spendd analyze", "-format"}},
		{"flags after FILE", []string{"analyze", demoTracesFile, "--format", "json"}, exitOK, []string{`"schema_version"`}, nil},
		{"-- ends the flags", []string{"analyze", demoTracesFile, "--", "--format"}, exitError, nil, []string{"open --format"}},
		{"--version", []string{"--version"}, exitOK, []string{"spendd test", source.SemconvRef}, nil},
		{"-version", []string{"-version"}, exitOK, []string{"spendd test"}, nil},
		{"version with an argument", []string{"version", "extra"}, exitUsage, nil, []string{"version takes no arguments"}},
		{"version with an unknown flag", []string{"version", "--bogus"}, exitUsage, nil, []string{"bogus"}},
		{"help analyze", []string{"help", "analyze"}, exitOK, []string{"Usage: spendd analyze", "-format", "-group-by"}, nil},
		{"help reconcile", []string{"help", "reconcile"}, exitOK, []string{"Usage: spendd reconcile", "-billing"}, nil},
		{"help version", []string{"help", "version"}, exitOK, []string{"Usage: spendd version"}, nil},
		{"help unknown command", []string{"help", "frobnicate"}, exitUsage, nil, []string{`unknown command "frobnicate"`}},
		{"usage error has one prefix", []string{"analyze", "--format", "xml", demoTracesFile}, exitUsage, nil, []string{"spendd: --format must be"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := runSpendd(t, "", tt.args...)
			if code != tt.wantCode {
				t.Errorf("exit code %d, want %d\nstdout:\n%s\nstderr:\n%s", code, tt.wantCode, stdout, stderr)
			}
			for _, w := range tt.wantStdout {
				if !strings.Contains(stdout, w) {
					t.Errorf("stdout lacks %q:\n%s", w, stdout)
				}
			}
			for _, w := range tt.wantStderr {
				if !strings.Contains(stderr, w) {
					t.Errorf("stderr lacks %q:\n%s", w, stderr)
				}
			}
		})
	}
}

func TestAnalyzeReadsStdin(t *testing.T) {
	data, err := os.ReadFile(demoTracesFile)
	if err != nil {
		t.Fatal(err)
	}
	want := analyzeOK(t, "--teams", demoTeamsFile, demoTracesFile)
	code, got, stderr := runSpendd(t, string(data), "analyze", "--teams", demoTeamsFile, "-")
	if code != exitOK || got != want {
		t.Errorf("stdin run: exit %d, stderr %q; output equal to file run: %v", code, stderr, got == want)
	}
}

func TestAnalyzeReadsStdinWithFlagsAfterIt(t *testing.T) {
	data, err := os.ReadFile(demoTracesFile)
	if err != nil {
		t.Fatal(err)
	}
	want := analyzeOK(t, "--teams", demoTeamsFile, demoTracesFile)
	code, got, stderr := runSpendd(t, string(data), "analyze", "-", "--teams", demoTeamsFile)
	if code != exitOK || got != want {
		t.Errorf("stdin run: exit %d, stderr %q; output equal to file run: %v", code, stderr, got == want)
	}
}

// TestFocusCSVWarningsGoToStderr: the CSV has no place for warnings, so they go to stderr
// and stdout stays pure CSV.
func TestFocusCSVWarningsGoToStderr(t *testing.T) {
	code, stdout, stderr := runSpendd(t, "", "analyze", "--format", "focus-csv", fixturePath("unpriced_model"))
	if code != exitOK {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "spendd: warning: UNPRICED mistral_ai/mistral-large-3") {
		t.Errorf("stderr lacks the unpriced warning:\n%s", stderr)
	}
	if _, err := csv.NewReader(strings.NewReader(stdout)).ReadAll(); err != nil || strings.Contains(stdout, "UNPRICED") {
		t.Errorf("stdout is not pure CSV (%v):\n%s", err, stdout)
	}
}

func TestAnalyzePriceOverridePricesUnknownModel(t *testing.T) {
	fixture := fixturePath("unpriced_model")
	if out := analyzeOK(t, fixture); !strings.Contains(out, "UNPRICED mistral_ai/mistral-large-3") {
		t.Fatalf("fixture should be unpriced without the override:\n%s", out)
	}
	path := filepath.Join(t.TempDir(), "prices.yaml")
	override := "version: override-test\ncurrency: USD\nunit: per_1m_tokens\nmodels:\n" +
		"  - {provider: mistral_ai, model: mistral-large-3, input: 0.5, output: 1.5}\n"
	if err := os.WriteFile(path, []byte(override), 0o600); err != nil {
		t.Fatal(err)
	}
	out := analyzeOK(t, "--prices", path, fixture)
	if strings.Contains(strings.ToLower(out), "unpriced") {
		t.Errorf("override did not price the model:\n%s", out)
	}
	// 0.025 (claude-haiku-5-5) + 300,000 × $0.5/1M + 20,000 × $1.5/1M = 0.205
	for _, want := range []string{"0.2050\n", "+override-test, USD list prices"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// A teams file written for cardinalityd loads unchanged. Its metric label keys match nothing
// here, which is said, and its default names the team of everything left over.
func TestAnalyzeReadsCardinalitydTeamsFile(t *testing.T) {
	const doc = `# Ownership rules for the demo: first match wins.
version: 1
default: unowned
rules:
  - owner: payments
    match:
      __name__: ["fixture_numeric_*", "fixture_path_*"]
  - owner: platform
    match:
      env: [prod]
`
	path := filepath.Join(t.TempDir(), "teams.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	out := analyzeOK(t, "--teams", path, "--group-by", "team", demoTracesFile)
	for _, want := range []string{
		"unowned",
		"Unassigned: $0.6670 (100.0%) matched no team\n",
		`teams file: rules match on "__name__", which is not a resource attribute spendd reads`,
		`teams file: rules match on "env", which is not a resource attribute spendd reads`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, notWant := range []string{"payments", "platform", "(unassigned)"} {
		if strings.Contains(out, notWant) {
			t.Errorf("output has %q:\n%s", notWant, out)
		}
	}
}

func TestAnalyzeRejectsBadTeamsFile(t *testing.T) {
	dir := t.TempDir()
	tests := []struct{ name, content string }{
		{"wrong version", "version: 2\nrules: []\n"},
		{"rule without an owner", "version: 1\nrules:\n  - match:\n      service.name: [x]\n"},
		{"the format spendd used before cardinalityd's", "version: 1\nteams:\n  - name: x\n    match:\n      - service.name: x\n"},
		{"not YAML", "version: [\n"},
		{"missing file", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(tt.name, " ", "-")+".yaml")
			if tt.content != "" {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			code, _, stderr := runSpendd(t, "", "analyze", "--teams", path, demoTracesFile)
			if code != exitError || !strings.Contains(stderr, path) {
				t.Errorf("exit %d, want %d with the file path in:\n%s", code, exitError, stderr)
			}
		})
	}
}

// TestPrivacyCanaryNeverLeaks: prompt and completion content must not reach any output.
func TestPrivacyCanaryNeverLeaks(t *testing.T) {
	fixtures := append([]string{demoTracesFile, demoMetricsFile}, otlpFixtures(t)...)
	for _, fixture := range []string{demoTracesFile, fixturePath("content_canary")} {
		if data, err := os.ReadFile(fixture); err != nil || !bytes.Contains(data, []byte(contentCanary)) {
			t.Fatalf("%s must contain the canary for this test to mean anything (%v)", fixture, err)
		}
	}
	for _, fixture := range fixtures {
		for _, format := range formats {
			t.Run(filepath.Base(fixture)+"/"+format, func(t *testing.T) {
				code, stdout, stderr := runSpendd(t, "", "analyze", "--teams", demoTeamsFile, "--format", format, fixture)
				if code != exitOK || stdout == "" {
					t.Fatalf("exit %d, stderr:\n%s", code, stderr)
				}
				if strings.Contains(stdout+stderr, contentCanary) {
					t.Errorf("content canary leaked:\n%s%s", stdout, stderr)
				}
			})
		}
	}
}

// TestPrivacyCanaryNeverLeaksFromReconcile: the same guarantee for the reconcile outputs.
func TestPrivacyCanaryNeverLeaksFromReconcile(t *testing.T) {
	for _, format := range []string{"table", "json"} {
		t.Run(format, func(t *testing.T) {
			args := []string{"reconcile", "--billing", demoCostReport, "--format", format, demoTracesFile, fixturePath("content_canary")}
			code, stdout, stderr := runSpendd(t, "", args...)
			if code != exitOK || stdout == "" {
				t.Fatalf("exit %d, stderr:\n%s", code, stderr)
			}
			if strings.Contains(stdout+stderr, contentCanary) {
				t.Errorf("content canary leaked:\n%s%s", stdout, stderr)
			}
		})
	}
}

func TestPrivacyMalformedPayloadErrorHidesContent(t *testing.T) {
	tests := []struct{ name, payload string }{
		{"truncated JSON", `{"resourceSpans":[{"resource":{"attributes":[{"key":"gen_ai.prompt","value":{"stringValue":"` + contentCanary},
		{"invalid JSON token", `{"resourceSpans":[` + contentCanary + `]}`},
		{"valid JSON, invalid OTLP", `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` + contentCanary + `"}]}]}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "malformed.jsonl")
			if err := os.WriteFile(path, []byte(tt.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr := runSpendd(t, "", "analyze", path)
			if code != exitError || stderr == "" {
				t.Errorf("exit %d with stderr %q, want exit %d and an error", code, stderr, exitError)
			}
			if strings.Contains(stdout+stderr, contentCanary) {
				t.Errorf("content canary leaked:\n%s%s", stdout, stderr)
			}
		})
	}
}

func TestDeterministicOutput(t *testing.T) {
	// Every fixture in one run: the most map iteration there is to get wrong.
	files := append([]string{demoTracesFile}, otlpFixtures(t)...)
	for _, format := range formats {
		t.Run(format, func(t *testing.T) {
			args := append([]string{"--teams", demoTeamsFile, "--format", format}, files...)
			first := analyzeOK(t, args...)
			for run := 2; run <= 5; run++ {
				if got := analyzeOK(t, args...); got != first {
					t.Fatalf("run %d differs from run 1", run)
				}
			}
		})
	}
}

// analysis is the part of the JSON output the fixture expectations check.
type analysis struct {
	Totals struct {
		Tokens         int64  `json:"tokens"`
		CostUSD        string `json:"cost_usd"`
		UnpricedTokens int64  `json:"unpriced_tokens"`
	} `json:"totals"`
	Counting map[string]int `json:"counting"`
	Rows     []struct {
		Model    string  `json:"model"`
		CostUSD  *string `json:"cost_usd"`
		Unpriced bool    `json:"unpriced"`
	} `json:"rows"`
	Warnings []string `json:"warnings"`
}

// TestFixtureExpectations states what each fixture is for, independently of the golden
// files, so a wrong golden-update cannot quietly redefine it. Amounts are worked out by
// hand from internal/pricing/prices.yaml.
func TestFixtureExpectations(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		tokens         int64
		cost           string
		unpriced       int64
		counting       map[string]int
		warning        string
		unpricedModels []string
	}{
		{
			name: "demo", args: []string{"--teams", demoTeamsFile, demoTracesFile},
			tokens: 1_295_000, cost: "0.667", unpriced: 460_000,
			counting: map[string]int{"spans_counted": 7, "duplicate_spans": 2, "aggregate_spans": 1, "wrapper_spans": 1, "deprecated_spans": 1},
			warning:  "UNPRICED groq/llama-3.3-70b-versatile", unpricedModels: []string{"llama-3.3-70b-versatile"},
		},
		{
			name: "new_names", args: []string{fixturePath("new_names")}, tokens: 93_500, cost: "0.2085",
			counting: map[string]int{"spans_counted": 3, "deprecated_spans": 0},
		},
		{
			name: "old_names", args: []string{fixturePath("old_names")}, tokens: 93_500, cost: "0.2085",
			counting: map[string]int{"spans_counted": 3, "deprecated_spans": 2},
		},
		{
			name: "retry_storm", args: []string{fixturePath("retry_storm")}, tokens: 119_000, cost: "0.053",
			counting: map[string]int{"spans_seen": 19, "usage_spans": 3, "spans_counted": 3, "duplicate_spans": 4, "duplicate_responses": 0},
		},
		{
			name: "unpriced_model", args: []string{fixturePath("unpriced_model")}, tokens: 530_000, cost: "0.025", unpriced: 320_000,
			counting: map[string]int{"spans_counted": 2},
			warning:  "UNPRICED mistral_ai/mistral-large-3", unpricedModels: []string{"mistral-large-3"},
		},
		{
			// The tool span is the only record of its 600 tokens; it names no model.
			name: "agent_parents", args: []string{fixturePath("agent_parents")}, tokens: 14_100, cost: "0.0157", unpriced: 600,
			counting: map[string]int{"spans_seen": 7, "usage_spans": 6, "aggregate_spans": 3, "wrapper_spans": 1, "spans_counted": 2},
			warning:  "UNPRICED (unknown)/(unknown): 600 tokens", unpricedModels: []string{"(unknown)"},
		},
		{
			// Two apps behind a shared gateway: the gateway's records, charged to the apps.
			name: "gateway", args: []string{fixturePath("gateway")}, tokens: 18_000, cost: "0.06",
			counting: map[string]int{
				"spans_counted": 2, "wrapper_spans": 1, "downstream_spans": 1, "duplicate_responses": 1,
				"points_counted": 0, "points_not_selected": 2,
			},
		},
		{
			name: "content_canary", args: []string{fixturePath("content_canary")}, tokens: 3_500, cost: "0.0037",
			counting: map[string]int{"spans_seen": 5, "spans_counted": 2, "log_payloads": 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var a analysis
			if err := json.Unmarshal([]byte(analyzeOK(t, append([]string{"--format", "json"}, tt.args...)...)), &a); err != nil {
				t.Fatal(err)
			}
			if a.Totals.Tokens != tt.tokens || a.Totals.CostUSD != tt.cost || a.Totals.UnpricedTokens != tt.unpriced {
				t.Errorf("totals = %+v, want tokens %d cost %s unpriced %d", a.Totals, tt.tokens, tt.cost, tt.unpriced)
			}
			for k, want := range tt.counting {
				if got, ok := a.Counting[k]; !ok || got != want {
					t.Errorf("counting.%s = %d (present %v), want %d", k, got, ok, want)
				}
			}
			if tt.warning != "" && !strings.Contains(strings.Join(a.Warnings, "\n"), tt.warning) {
				t.Errorf("warnings %q lack %q", a.Warnings, tt.warning)
			}
			if tt.warning == "" && len(a.Warnings) > 0 {
				t.Errorf("unexpected warnings %q", a.Warnings)
			}
			for _, r := range a.Rows {
				wantUnpriced := slices.Contains(tt.unpricedModels, r.Model)
				if r.Unpriced != wantUnpriced || (r.CostUSD == nil) != wantUnpriced {
					t.Errorf("row %s: unpriced %v, cost %v; want unpriced %v with a null cost exactly when unpriced", r.Model, r.Unpriced, r.CostUSD, wantUnpriced)
				}
			}
		})
	}
}

// TestOldAndNewNamesCostTheSame: deprecated attribute names must change nothing but the
// deprecated counter.
func TestOldAndNewNamesCostTheSame(t *testing.T) {
	decode := func(name string) map[string]any {
		var doc map[string]any
		if err := json.Unmarshal([]byte(analyzeOK(t, "--format", "json", fixturePath(name))), &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	current, deprecated := decode("new_names"), decode("old_names")
	cc, dc := current["counting"].(map[string]any), deprecated["counting"].(map[string]any)
	if cc["deprecated_spans"] != 0.0 || dc["deprecated_spans"] == 0.0 {
		t.Fatalf("fixtures do not exercise deprecated names: deprecated_spans new=%v old=%v", cc["deprecated_spans"], dc["deprecated_spans"])
	}
	delete(cc, "deprecated_spans")
	delete(dc, "deprecated_spans")
	if !reflect.DeepEqual(current, deprecated) {
		got, _ := json.MarshalIndent(deprecated, "", "  ")
		want, _ := json.MarshalIndent(current, "", "  ")
		t.Errorf("old names analyse differently from new names\nold:\n%s\nnew:\n%s", got, want)
	}
}

// TestGatewayCallsAreChargedToTheCaller: the row carries the gateway's provider and model
// and the calling application's service.
func TestGatewayCallsAreChargedToTheCaller(t *testing.T) {
	var a struct {
		Rows []struct {
			Service  string `json:"service"`
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Tokens   int64  `json:"tokens"`
			Signal   string `json:"signal"`
		} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(analyzeOK(t, "--format", "json", fixturePath("gateway"))), &a); err != nil {
		t.Fatal(err)
	}
	charged := map[string]int64{}
	for _, r := range a.Rows {
		if r.Provider != "anthropic" || r.Model != "claude-sonnet-5-5" || r.Signal != "spans" {
			t.Errorf("row %+v: want the gateway's provider and model, counted from spans", r)
		}
		charged[r.Service] += r.Tokens
	}
	if len(charged) != 2 || charged["checkout-api"] != 12_000 || charged["search-api"] != 6_000 {
		t.Errorf("charged = %v, want checkout-api 12000 and search-api 6000 and nothing for the gateway", charged)
	}
}
