package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexremn/spendd/internal/attribution"
	"github.com/alexremn/spendd/internal/pricing"
)

func write(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTeams(t *testing.T) {
	t.Run("no path means no mapping", func(t *testing.T) {
		r, err := Teams("")
		if err != nil || r != nil {
			t.Fatalf("Teams(\"\") = %v, %v; want nil, nil", r, err)
		}
		if got, matched := r.Team(func(string) string { return "x" }); got != attribution.Unassigned || matched {
			t.Errorf("nil rules assigned %q, matched %v", got, matched)
		}
	})
	t.Run("valid file", func(t *testing.T) {
		r, err := Teams(write(t, "teams.yaml", "version: 1\nrules:\n  - owner: a\n    match:\n      service.name: [svc]\n"))
		if err != nil {
			t.Fatal(err)
		}
		if got, matched := r.Team(func(string) string { return "svc" }); got != "a" || !matched {
			t.Errorf("team = %q, matched %v; want a, true", got, matched)
		}
	})
	t.Run("the pre-cardinalityd format is refused", func(t *testing.T) {
		path := write(t, "teams.yaml", "version: 1\nteams:\n  - name: a\n    match:\n      - service.name: svc\n")
		if _, err := Teams(path); err == nil || !strings.Contains(err.Error(), "teams") {
			t.Errorf("err = %v, want it to name the unknown field", err)
		}
	})
	t.Run("invalid file names its path", func(t *testing.T) {
		path := write(t, "teams.yaml", "version: 7\n")
		if _, err := Teams(path); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("err = %v, want it to name %s", err, path)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		if _, err := Teams(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
			t.Error("want an error")
		}
	})
}

func TestPrices(t *testing.T) {
	day := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	input := func(tbl *pricing.Table, provider, model string) string {
		e, ok := tbl.Lookup(provider, model, day)
		if !ok {
			return "none"
		}
		r, _ := e.Rate(pricing.Input)
		return pricing.Decimal(r)
	}

	embedded, err := Prices("")
	if err != nil {
		t.Fatal(err)
	}
	if got := input(embedded, "anthropic", "claude-sonnet-5-5"); got != "2" {
		t.Fatalf("embedded claude-sonnet-5-5 input = %s, want 2", got)
	}

	over := write(t, "prices.yaml", "version: mine\ncurrency: USD\nunit: per_1m_tokens\nmodels:\n"+
		"  - {provider: anthropic, model: claude-sonnet-5-5, input: 1.5, output: 7}\n"+
		"  - {provider: groq, model: llama-x, input: 0.5, output: 0.7}\n")
	merged, err := Prices(over)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ provider, model, want string }{
		{"anthropic", "claude-sonnet-5-5", "1.5"}, // replaced
		{"groq", "llama-x", "0.5"},                // added
		{"openai", "gpt-4o", "2.5"},               // kept from the embedded table
	} {
		if got := input(merged, tt.provider, tt.model); got != tt.want {
			t.Errorf("%s/%s input = %s, want %s", tt.provider, tt.model, got, tt.want)
		}
	}
	if !strings.HasSuffix(merged.Version, "+mine") {
		t.Errorf("merged version = %q, want it to name both tables", merged.Version)
	}
	if got := input(embedded, "groq", "llama-x"); got != "none" {
		t.Error("layering a table changed the embedded one")
	}

	bad := write(t, "bad.yaml", "version: x\ncurrency: EUR\nunit: per_1m_tokens\n")
	if _, err := Prices(bad); err == nil || !strings.Contains(err.Error(), bad) {
		t.Errorf("err = %v, want it to name %s", err, bad)
	}
}

func TestReadRefusesOversizedFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "huge.yaml")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	// A sparse file: one byte past the limit without writing 8 MiB.
	if err := f.Truncate(maxFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := read(path); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("err = %v, want a size error", err)
	}
	// teams.yaml is bounded by the attribution package, at a lower limit.
	if _, err := Teams(path); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Errorf("Teams: err = %v, want a size error", err)
	}

	exact := filepath.Join(t.TempDir(), "exact.yaml")
	if err := os.WriteFile(exact, []byte(strings.Repeat("#", maxFileBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := read(exact); err != nil || len(data) != maxFileBytes {
		t.Errorf("a file of exactly the limit must be read: %d bytes, %v", len(data), err)
	}
}
