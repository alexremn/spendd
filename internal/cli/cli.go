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
	"strings"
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

// usageError marks command-line mistakes.
type usageError struct{ error }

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
	case "version", "--version", "-version":
		err = runVersion(args[1:], stdout, stderr, version)
	case "-h", "--help", "help":
		return runHelp(args[1:], stdin, stdout, stderr, version)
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
	case errors.As(err, new(usageError)):
		fmt.Fprintf(stderr, "spendd: %s\n", output.Clean(err.Error()))
		return exitUsage
	default:
		fmt.Fprintf(stderr, "spendd: %s\n", output.Clean(err.Error()))
		return exitError
	}
}

func usagef(format string, a ...any) error {
	return usageError{fmt.Errorf(format, a...)}
}

// runHelp prints the top-level usage, or the flags of one command. Help that was asked
// for goes to stdout.
func runHelp(args []string, stdin io.Reader, stdout, stderr io.Writer, version string) int {
	switch {
	case len(args) == 0:
		fmt.Fprint(stdout, usage)
		return exitOK
	case len(args) == 1 && (args[0] == "analyze" || args[0] == "reconcile" || args[0] == "version"):
		return Run([]string{args[0], "-h"}, stdin, stdout, stdout, version)
	default:
		fmt.Fprintf(stderr, "spendd: unknown command %q\n\n%s", strings.Join(args, " "), usage)
		return exitUsage
	}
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
		if err := source.ReadFiles(files, stdin, batch); err != nil {
			return nil, nil, err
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
		fmt.Fprintf(stderr, "Usage: spendd %s\n", synopsis)
		n := 0
		fs.VisitAll(func(*flag.Flag) { n++ })
		if n > 0 {
			fmt.Fprint(stderr, "\nFlags:\n")
			fs.PrintDefaults()
		}
	}
	return fs
}

// parse parses flags, mapping flag errors to usage errors, and returns the positional
// arguments. Flags may come after positional arguments; "--" ends the flags.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, usagef("%v", err)
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return positional, nil
		}
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			return append(positional, rest...), nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

func runAnalyze(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := newFlagSet("analyze", stderr, "analyze [flags] [FILE...]")
	var tf telemetryFlags
	tf.register(fs)
	format := fs.String("format", "table", "output format: table, json or focus-csv")
	groupBy := fs.String("group-by", "team,service,model,token_type", "table columns: day, team, service, namespace, environment, provider, model, token_type")
	files, err := parse(fs, args)
	if err != nil {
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

	res, _, err := tf.analyse(files, stdin, stderr)
	if err != nil {
		return err
	}
	switch *format {
	case "json":
		return output.JSON(stdout, res)
	case "focus-csv":
		if err := output.FocusCSV(stdout, res); err != nil {
			return err
		}
		// A CSV row has no place for warnings: stderr keeps stdout pure CSV.
		for _, w := range res.Warnings {
			fmt.Fprintf(stderr, "spendd: warning: %s\n", output.Clean(w))
		}
		return nil
	default:
		return output.Table(stdout, res, dims)
	}
}

func runVersion(args []string, stdout, stderr io.Writer, version string) error {
	extra, err := parse(newFlagSet("version", stderr, "version"), args)
	if err != nil {
		return err
	}
	if len(extra) > 0 {
		return usagef("version takes no arguments, got %q", extra[0])
	}
	table, err := pricing.Default()
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "spendd %s\nsemconv: %s @ %s\n         %s\nprices:  table %s (verified %s)\nfocus:   v%s (focus-csv output)\n",
		version, source.SemconvRepository, source.SemconvRef, source.SemconvSchemaURL,
		table.Version, table.VerifiedOn, output.FocusVersion)
	return err
}
