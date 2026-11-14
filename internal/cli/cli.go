// Package cli implements the spendd command line. It owns flags, wiring and exit codes;
// all behaviour lives in the library packages.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/alexremn/spendd/internal/analyze"
	"github.com/alexremn/spendd/internal/config"
	"github.com/alexremn/spendd/internal/output"
	"github.com/alexremn/spendd/internal/pricing"
	"github.com/alexremn/spendd/internal/source"
)

// Exit codes.
const (
	exitOK    = 0
	exitError = 1 // the run failed
	exitUsage = 2 // the command line was wrong
)

const usage = `spendd — AI spend attribution from the telemetry you already emit.

Usage:
  spendd analyze   [flags] [FILE...]   cost by team, service, model and token type
  spendd reconcile [flags] [FILE...]   telemetry cost vs. a provider billing export
  spendd version                       version, pinned semantic conventions, price table

FILE is OTLP JSON as written by the OpenTelemetry Collector file exporter ("-" for stdin).
Run "spendd <command> -h" for the flags of a command.
`

// errUsage marks command-line mistakes.
var errUsage = errors.New("usage")

// Run executes spendd with args (without the program name) and returns the exit code.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer, version string) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	var err error
	switch args[0] {
	case "analyze":
		err = runAnalyze(args[1:], stdin, stdout, stderr)
	case "reconcile":
		err = runReconcile(args[1:], stdin, stdout, stderr)
	case "version":
		err = runVersion(stdout, version)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return exitOK
	default:
		fmt.Fprintf(stderr, "spendd: unknown command %q\n\n%s", args[0], usage)
		return exitUsage
	}
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, flag.ErrHelp):
		return exitOK
	// Errors can embed provider and model names taken from telemetry: never raw to a terminal.
	case errors.Is(err, errUsage):
		fmt.Fprintf(stderr, "spendd: %s\n", output.Clean(err.Error()))
		return exitUsage
	default:
		fmt.Fprintf(stderr, "spendd: %s\n", output.Clean(err.Error()))
		return exitError
	}
}

func usagef(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errUsage, fmt.Sprintf(format, a...))
}

// telemetryFlags are the flags shared by every command that reads telemetry.
type telemetryFlags struct {
	source    string
	listen    string
	duration  time.Duration
	teams     string
	prices    string
	countFrom string
}

func (t *telemetryFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&t.source, "source", "otlp-file", "telemetry source: otlp-file or otlp-http")
	fs.StringVar(&t.listen, "listen", "127.0.0.1:4318", "otlp-http: address to receive OTLP/HTTP on. Unauthenticated plaintext: anyone who can reach it can add fake usage or exhaust memory, so keep it on loopback or a trusted network")
	fs.DurationVar(&t.duration, "duration", 30*time.Second, "otlp-http: how long to receive before analysing (Ctrl-C ends early)")
	fs.StringVar(&t.teams, "teams", "", "teams.yaml mapping resource attributes to teams")
	fs.StringVar(&t.prices, "prices", "", "price table layered on top of the embedded one")
	fs.StringVar(&t.countFrom, "count-from", "auto", "signal to count tokens from: auto, spans or metrics")
}

// analyse reads telemetry from the configured source and runs the analysis.
func (t *telemetryFlags) analyse(files []string, stdin io.Reader, stderr io.Writer) (*analyze.Result, *pricing.Table, error) {
	switch analyze.CountFrom(t.countFrom) {
	case analyze.CountAuto, analyze.CountSpans, analyze.CountMetrics:
	default:
		return nil, nil, usagef("--count-from must be auto, spans or metrics, got %q", t.countFrom)
	}
	teams, err := config.Teams(t.teams)
	if err != nil {
		return nil, nil, err
	}
	prices, err := config.Prices(t.prices)
	if err != nil {
		return nil, nil, err
	}

	batch := &source.Batch{}
	switch t.source {
	case "otlp-file":
		if len(files) == 0 {
			return nil, nil, usagef("--source otlp-file needs at least one FILE (or - for stdin)")
		}
		for _, f := range files {
			if err := source.ReadFile(f, stdin, batch); err != nil {
				return nil, nil, err
			}
		}
	case "otlp-http":
		if len(files) > 0 {
			return nil, nil, usagef("--source otlp-http takes no FILE arguments")
		}
		if t.duration <= 0 {
			return nil, nil, usagef("--duration must be positive")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx, cancel := context.WithTimeout(ctx, t.duration)
		defer cancel()
		if err := source.Receive(ctx, t.listen, batch, stderr); err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, usagef("--source must be otlp-file or otlp-http, got %q", t.source)
	}

	res, err := analyze.Run(batch, analyze.Options{
		CountFrom: analyze.CountFrom(t.countFrom),
		Prices:    prices,
		Teams:     teams,
	})
	if err != nil {
		return nil, nil, err
	}
	return res, prices, nil
}

func newFlagSet(name string, stderr io.Writer, synopsis string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: spendd %s\n\nFlags:\n", synopsis)
		fs.PrintDefaults()
	}
	return fs
}

// parse parses flags, mapping flag errors to usage errors.
func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usagef("%v", err)
	}
	return nil
}

func runAnalyze(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := newFlagSet("analyze", stderr, "analyze [flags] [FILE...]")
	var tf telemetryFlags
	tf.register(fs)
	format := fs.String("format", "table", "output format: table, json or focus-csv")
	groupBy := fs.String("group-by", "team,service,model,token_type", "table columns: day, team, service, namespace, environment, provider, model, token_type")
	if err := parse(fs, args); err != nil {
		return err
	}
	dims, err := output.ParseGroupBy(*groupBy)
	if err != nil {
		return usagef("%v", err)
	}
	switch *format {
	case "table", "json", "focus-csv":
	default:
		return usagef("--format must be table, json or focus-csv, got %q", *format)
	}

	res, _, err := tf.analyse(fs.Args(), stdin, stderr)
	if err != nil {
		return err
	}
	switch *format {
	case "json":
		return output.JSON(stdout, res)
	case "focus-csv":
		return output.FocusCSV(stdout, res)
	default:
		return output.Table(stdout, res, dims)
	}
}

func runVersion(stdout io.Writer, version string) error {
	table, err := pricing.Default()
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "spendd %s\nsemconv: %s @ %s\n         %s\nprices:  table %s (verified %s)\nfocus:   v%s (focus-csv output)\n",
		version, source.SemconvRepository, source.SemconvRef, source.SemconvSchemaURL,
		table.Version, table.VerifiedOn, output.FocusVersion)
	return err
}
