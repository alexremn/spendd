package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	demoCostReport = "../../testdata/demo/anthropic_cost_report.json"
	demoAnalytics  = "../../testdata/demo/anthropic_analytics_cost.json"
	demoBillingCSV = "../../testdata/demo/billing.csv"
)

func reconcileCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = Run(append([]string{"reconcile"}, args...), strings.NewReader(""), &out, &errOut, "test")
	return code, out.String(), errOut.String()
}

func TestReconcileCommandTable(t *testing.T) {
	for _, billing := range []string{demoCostReport, demoAnalytics, demoBillingCSV} {
		t.Run(billing, func(t *testing.T) {
			code, out, errOut := reconcileCLI(t, "--billing", billing, "--teams", demoTeamsFile, demoTracesFile)
			if code != exitOK {
				t.Fatalf("exit %d, stderr: %s", code, errOut)
			}
			for _, want := range []string{
				"DAY         MODEL              BILLED  ATTRIBUTED  UNATTRIBUTED  COVERAGE  STATUS\n",
				"2026-11-10  claude-haiku-5-5   0.1500      0.0000        0.1500      0.0%  no_telemetry\n",
				"2026-11-10  claude-opus-5-5    0.1500      0.0000        0.1500      0.0%  no_telemetry\n",
				"2026-11-10  claude-sonnet-5-5  0.4730      0.3730        0.1000     78.9%  under_attributed\n",
				"TOTAL                          0.7730      0.3730        0.4000     48.3%\n",
				"Unattributed: $0.4000 of $0.7730 billed token spend (51.7%) is not explained by telemetry\n",
				"Not token-attributable: $0.0300\n",
				"$0.294 of priced telemetry cost is for providers or days the billing export does not cover",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("output does not contain %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestReconcileCommandJSON(t *testing.T) {
	for _, billing := range []string{demoCostReport, demoAnalytics, demoBillingCSV} {
		code, out, errOut := reconcileCLI(t, "--billing", billing, "--format", "json", demoTracesFile)
		if code != exitOK {
			t.Fatalf("%s: exit %d, stderr: %s", billing, code, errOut)
		}
		var doc struct {
			Billing struct {
				Format string `json:"format"`
			} `json:"billing"`
			Totals map[string]any `json:"totals"`
			Rows   []struct {
				Model        string `json:"model"`
				Status       string `json:"status"`
				Billed       string `json:"billed_usd"`
				Attributed   string `json:"attributed_usd"`
				Unattributed string `json:"unattributed_usd"`
			} `json:"rows"`
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("%s: invalid JSON: %v", billing, err)
		}
		for k, want := range map[string]any{"billed_usd": "0.773", "attributed_usd": "0.373", "unattributed_usd": "0.4", "over_attributed_usd": "0", "coverage": "0.4825", "credits_usd": "0", "other_usd": "0.03", "out_of_scope_usd": "0.294"} {
			if doc.Totals[k] != want {
				t.Errorf("%s: totals.%s = %v, want %v", billing, k, doc.Totals[k], want)
			}
		}
		var rows []string
		for _, r := range doc.Rows {
			rows = append(rows, strings.Join([]string{r.Model, r.Billed, r.Attributed, r.Unattributed, r.Status}, " "))
		}
		got := strings.Join(rows, "\n")
		want := "claude-haiku-5-5 0.15 0 0.15 no_telemetry\nclaude-opus-5-5 0.15 0 0.15 no_telemetry\nclaude-sonnet-5-5 0.473 0.373 0.1 under_attributed"
		if got != want {
			t.Errorf("%s (%s) rows:\n%s\nwant:\n%s", billing, doc.Billing.Format, got, want)
		}
	}
}

func TestReconcileAcceptsFlagsAfterFiles(t *testing.T) {
	code, out, errOut := reconcileCLI(t, demoTracesFile, "--billing", demoCostReport, "--format", "json")
	if code != exitOK || !json.Valid([]byte(out)) {
		t.Fatalf("exit %d, valid JSON %v, stderr: %s", code, json.Valid([]byte(out)), errOut)
	}
}

func TestReconcileCommandErrors(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{"missing --billing", []string{demoTracesFile}, exitUsage, "--billing FILE is required"},
		{"bad --billing-format", []string{"--billing", demoCostReport, "--billing-format", "pdf", demoTracesFile}, exitUsage, "--billing-format must be"},
		{"bad --format", []string{"--billing", demoCostReport, "--format", "focus-csv", demoTracesFile}, exitUsage, "--format must be table or json"},
		{"nonexistent billing file", []string{"--billing", "does-not-exist.json", demoTracesFile}, exitError, "open billing export"},
		{"billing format does not match the file", []string{"--billing", demoBillingCSV, "--billing-format", "anthropic-cost-report", demoTracesFile}, exitError, "billing.csv: anthropic-cost-report: page 1"},
		{"no telemetry files", []string{"--billing", demoCostReport}, exitUsage, "needs at least one FILE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, out, errOut := reconcileCLI(t, tt.args...)
			if code != tt.wantCode {
				t.Errorf("exit %d, want %d (stderr: %s)", code, tt.wantCode, errOut)
			}
			if !strings.Contains(errOut, tt.wantErr) {
				t.Errorf("stderr %q does not contain %q", errOut, tt.wantErr)
			}
			if out != "" {
				t.Errorf("stdout not empty: %s", out)
			}
		})
	}
}

// A sparse file costs no disk; reading it costs the cap in memory once per case.
func TestReadBillingEnforcesTheSizeCap(t *testing.T) {
	for _, tt := range []struct {
		name    string
		size    int64
		wantErr bool
	}{
		{"at the cap", maxBillingBytes, false},
		{"one byte over", maxBillingBytes + 1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bill.csv")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(tt.size); err != nil {
				t.Fatal(err)
			}
			f.Close()

			data, err := readBilling(path)

			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "larger than 64 MiB") {
					t.Errorf("error = %v, want the size cap", err)
				}
				return
			}
			if err != nil || int64(len(data)) != tt.size {
				t.Errorf("read %d bytes, err %v; want %d bytes", len(data), err, tt.size)
			}
		})
	}
}

// TestGoldenReconcile pins the demo reconciliation: spans and metrics against the bill.
func TestGoldenReconcile(t *testing.T) {
	base := []string{"--billing", demoCostReport, "--teams", demoTeamsFile}
	telemetry := []string{demoTracesFile, demoMetricsFile}
	for name, format := range map[string]string{"reconcile_table.txt": "table", "reconcile.json": "json"} {
		t.Run(name, func(t *testing.T) {
			args := append(append(append([]string{}, base...), "--format", format), telemetry...)
			code, stdout, stderr := reconcileCLI(t, args...)
			if code != exitOK || stderr != "" {
				t.Fatalf("exit %d, stderr:\n%s", code, stderr)
			}
			golden(t, name, []byte(stdout))
		})
	}
}
