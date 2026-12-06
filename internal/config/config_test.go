package config

import (
	"errors"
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
		if _, err := Teams(path); err == nil || !strings.Contains(err.Error(), "line 2: unknown key") {
			t.Errorf("err = %v, want it to name the line of the unknown key", err)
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

// Errors from loading a file name the file and the line, never what the file wrote there
// or the Go types it is decoded into.
func TestLoadErrorsDoNotQuoteTheFile(t *testing.T) {
	const canary = "c4n4ry"
	const prices = "version: t\ncurrency: USD\nunit: per_1m_tokens\n"
	tests := []struct {
		name, file, content, wantLine string
		load                          func(path string) error
	}{
		{"teams: unknown key", "teams.yaml", "version: 1\n" + canary + ": 1\nrules: []\n", "line 2", loadTeams},
		{"teams: not a mapping", "teams.yaml", canary + " not json\n", "line 1", loadTeams},
		{"teams: rules not a list", "teams.yaml", "version: 1\nrules: " + canary + "\n", "line 2", loadTeams},
		{"teams: version not an integer", "teams.yaml", "version: " + canary + "\nrules: []\n", "line 1", loadTeams},
		{"teams: multi-line version", "teams.yaml", "version: |\n  a`b`" + canary + "\n  x\nrules: []\n", "line 1", loadTeams},
		{"teams: rule not a mapping", "teams.yaml", "version: 1\nrules:\n  - |\n    ab\n    " + canary + "\n", "line 3", loadTeams},
		{"teams: key set twice", "teams.yaml", "version: 1\nversion: 1\nrules: []\n", "line 2", loadTeams},
		{"teams: match key without patterns", "teams.yaml", "version: 1\nrules:\n  - owner: a\n    match: {" + canary + ": []}\n", "", loadTeams},
		{"teams: empty pattern", "teams.yaml", "version: 1\nrules:\n  - owner: a\n    match: {" + canary + ": [\"\"]}\n", "", loadTeams},
		{"teams: match key twice", "teams.yaml", "version: 1\nrules:\n  - owner: a\n    match: {" + canary + ": [a], " + canary + ": [b]}\n", "line 4", loadTeams},
		{"teams: unknown anchor", "teams.yaml", "version: 1\nrules: *" + canary + "\n", "unknown anchor", loadTeams},
		{"teams: value holding the error's own words", "teams.yaml", "version: \"a` is not " + canary + "\"\nrules: []\n", "line 1", loadTeams},
		{"teams: value holding a backtick and into", "teams.yaml", "version: \"a` into " + canary + "\"\nrules: []\n", "line 1", loadTeams},
		{"teams: one-character anchor", "teams.yaml", "version: 1\nrules: *c\n", "unknown anchor", loadTeams},
		{"prices: unknown key", "prices.yaml", prices + canary + ": 1\n", "line 4", loadPrices},
		{"prices: models not a list", "prices.yaml", prices + "models: " + canary + "\n", "line 4", loadPrices},
		{"prices: price", "prices.yaml", prices + "models:\n  - {provider: p, model: m, input: " + canary + "}\n", "line 5", loadPrices},
		{"prices: currency", "prices.yaml", "version: t\ncurrency: " + canary + "\nunit: per_1m_tokens\n", "", loadPrices},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := write(t, tt.file, tt.content)

			err := tt.load(path)

			if err == nil {
				t.Fatal("want an error")
			}
			msg := err.Error()
			for _, leak := range []string{canary, "attribution.", "pricing.", "strictyaml.", "[]", "map[", "'c'"} {
				if strings.Contains(msg, leak) {
					t.Errorf("err = %q, contains %q", msg, leak)
				}
			}
			if !strings.Contains(msg, path) || !strings.Contains(msg, tt.wantLine) {
				t.Errorf("err = %q, want it to name %s and %q", msg, path, tt.wantLine)
			}
		})
	}
}

func loadTeams(path string) error {
	_, err := Teams(path)
	return err
}

func loadPrices(path string) error {
	_, err := Prices(path)
	return err
}

func TestPlainRemovesValuesThatHoldTheMessagesOwnWords(t *testing.T) {
	for _, msg := range []string{
		"line 1: cannot unmarshal !!str `a` is not c4n4ry` into int",
		"line 1: cannot unmarshal !!str `a` into c4n4ry` into int",
	} {
		if got := plain(errors.New(msg)).Error(); strings.Contains(got, "c4n4ry") {
			t.Errorf("plain(%q) = %q, still holds the value", msg, got)
		}
	}
}
