#!/bin/sh
# The 2-minute demo on synthetic fixture data. Run with `make demo` (inside the Go image).
set -eu

D=testdata/demo
go build -o /tmp/spendd ./cmd/spendd

step() {
	printf '\n\033[1m== %s\033[0m\n' "$1"
	printf '$ spendd %s\n\n' "$2"
}

step "1. Who spent what? Spans and metrics that apps already emit; no proxy." \
	"analyze --teams teams.yaml traces.jsonl metrics.jsonl"
/tmp/spendd analyze --teams $D/teams.yaml $D/traces.jsonl $D/metrics.jsonl

step "2. The same numbers, one line per team." \
	"analyze --teams teams.yaml --group-by team traces.jsonl metrics.jsonl"
/tmp/spendd analyze --teams $D/teams.yaml --group-by team $D/traces.jsonl $D/metrics.jsonl

step "3. How much of the invoice does telemetry explain?" \
	"reconcile --billing anthropic_cost_report.json --teams teams.yaml traces.jsonl metrics.jsonl"
/tmp/spendd reconcile --billing $D/anthropic_cost_report.json --teams $D/teams.yaml $D/traces.jsonl $D/metrics.jsonl

step "4. Hand it to FinOps: FOCUS-style CSV (first rows, first columns)." \
	"analyze --format focus-csv --teams teams.yaml traces.jsonl metrics.jsonl"
/tmp/spendd analyze --format focus-csv --teams $D/teams.yaml $D/traces.jsonl $D/metrics.jsonl | head -4 | cut -d, -f1-12

step "5. What is pinned." "version"
/tmp/spendd version
