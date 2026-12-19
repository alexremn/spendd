package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/alexremn/spendd/internal/output"
	"github.com/alexremn/spendd/internal/reconcile"
)

// maxBillingBytes bounds the billing export read into memory. A year of daily cost report
// pages grouped by description is a few MiB.
const maxBillingBytes = 64 << 20

func runReconcile(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := newFlagSet("reconcile", stderr, "reconcile --billing FILE [flags] [FILE...]")
	var tf telemetryFlags
	tf.register(fs)
	billing := fs.String("billing", "", "provider billing export (required): an Anthropic cost report or analytics cost response, or CSV date,provider,model,cost_usd[,token_type];\n"+
		"a CSV covers only the provider and date pairs it has rows for: a row with an empty model and cost_usd 0 covers one without cost")
	billingFormat := fs.String("billing-format", reconcile.FormatAuto, "billing export format: auto, anthropic-cost-report, anthropic-analytics-cost or csv")
	format := fs.String("format", "table", "output format: table or json")
	files, err := parse(fs, args)
	if err != nil {
		return err
	}
	if *billing == "" {
		return usagef("--billing FILE is required")
	}
	switch *billingFormat {
	case reconcile.FormatAuto, reconcile.FormatAnthropic, reconcile.FormatAnalytics, reconcile.FormatCSV:
	default:
		return usagef("--billing-format must be auto, anthropic-cost-report, anthropic-analytics-cost or csv, got %q", *billingFormat)
	}
	switch *format {
	case "table", "json":
	default:
		return usagef("--format must be table or json, got %q", *format)
	}

	// The bill is read first: it is cheaper than telemetry and fails faster.
	data, err := readBilling(*billing)
	if err != nil {
		return err
	}
	exp, err := reconcile.Parse(data, *billingFormat)
	if err != nil {
		return fmt.Errorf("%s: %w", *billing, err)
	}
	res, _, err := tf.analyse(files, stdin, stderr)
	if err != nil {
		return err
	}
	rep := reconcile.Run(res, exp)
	if *format == "json" {
		return output.ReconcileJSON(stdout, rep)
	}
	return output.ReconcileTable(stdout, rep)
}

func readBilling(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open billing export: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBillingBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read billing export %s: %w", path, err)
	}
	if len(data) > maxBillingBytes {
		return nil, fmt.Errorf("billing export %s: larger than %d MiB", path, maxBillingBytes>>20)
	}
	return data, nil
}
