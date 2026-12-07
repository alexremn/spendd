package attribution

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const sampleRules = `version: 1
default: nobody
rules:
  - owner: payments
    match:
      dept: [payments, billing-*]
  - owner: platform
    match:
      app: [gateway, proxy]
      env: ["prod-*"]
  - owner: prod-catch-all
    match:
      env: ["prod-*"]
`

func mustLoad(t *testing.T, src string) *Rules {
	t.Helper()
	r, err := Load(strings.NewReader(src))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	return r
}

func lookupIn(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestOwner_EvaluatesRulesInOrder(t *testing.T) {
	r := mustLoad(t, sampleRules)
	tests := []struct {
		name   string
		values map[string]string
		want   string
	}{
		{"literal pattern", map[string]string{"dept": "payments"}, "payments"},
		{"wildcard pattern", map[string]string{"dept": "billing-eu"}, "payments"},
		{"wildcard needs its literal prefix", map[string]string{"dept": "billing"}, "nobody"},
		{"every key must match", map[string]string{"app": "gateway", "env": "prod-eu"}, "platform"},
		{"any pattern of a key may match", map[string]string{"app": "proxy", "env": "prod-us"}, "platform"},
		{"one failing key fails the rule", map[string]string{"app": "gateway", "env": "dev"}, "nobody"},
		{"later rule matches when earlier fails", map[string]string{"app": "other", "env": "prod-us"}, "prod-catch-all"},
		{"first match wins", map[string]string{"dept": "payments", "app": "gateway", "env": "prod-1"}, "payments"},
		{"no values falls back to default", map[string]string{}, "nobody"},
		{"empty value never matches", map[string]string{"dept": ""}, "nobody"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Act
			got := r.Owner(lookupIn(tt.values))

			// Assert
			if got != tt.want {
				t.Errorf("Owner(%v) = %q, want %q", tt.values, got, tt.want)
			}
		})
	}
}

func TestOwner_EmptyValueNeverMatchesStar(t *testing.T) {
	r := mustLoad(t, "version: 1\nrules:\n  - owner: everyone\n    match:\n      k: [\"*\"]\n")

	if got := r.Owner(lookupIn(map[string]string{"k": ""})); got != "" {
		t.Errorf("Owner(k=\"\") = %q, want \"\"", got)
	}
	if got := r.Owner(lookupIn(map[string]string{"k": "x"})); got != "everyone" {
		t.Errorf("Owner(k=x) = %q, want everyone", got)
	}
}

func TestOwner_DefaultUnsetIsEmpty(t *testing.T) {
	r := mustLoad(t, "version: 1\nrules:\n  - owner: a\n    match:\n      k: [v]\n")

	if got := r.Owner(lookupIn(nil)); got != "" {
		t.Errorf("Owner() = %q, want \"\"", got)
	}
}

func TestOwner_LooksUpKeysInAscendingOrder(t *testing.T) {
	// Arrange
	r := mustLoad(t, "version: 1\nrules:\n  - owner: a\n    match:\n      zeta: [\"*\"]\n      alpha: [\"*\"]\n      mid: [\"*\"]\n")
	var calls []string
	lookup := func(key string) string {
		calls = append(calls, key)
		return "x"
	}

	// Act
	got := r.Owner(lookup)

	// Assert
	if got != "a" {
		t.Errorf("Owner() = %q, want a", got)
	}
	if want := []string{"alpha", "mid", "zeta"}; !slices.Equal(calls, want) {
		t.Errorf("lookup calls = %v, want %v", calls, want)
	}
}

func TestRules_NilReceiver(t *testing.T) {
	var r *Rules

	if got := r.Owner(lookupIn(map[string]string{"k": "v"})); got != "" {
		t.Errorf("nil Owner() = %q, want \"\"", got)
	}
	if got := r.Keys(); got != nil {
		t.Errorf("nil Keys() = %v, want nil", got)
	}
}

func TestKeys_SortedAndUnique(t *testing.T) {
	r := mustLoad(t, sampleRules)

	got := r.Keys()

	if want := []string{"app", "dept", "env"}; !slices.Equal(got, want) {
		t.Errorf("Keys() = %v, want %v", got, want)
	}
	got[0] = "mutated"
	if r.Keys()[0] != "app" {
		t.Error("Keys() returned the internal slice")
	}
}

func TestKeys_NoRules(t *testing.T) {
	r := mustLoad(t, "version: 1\ndefault: someone\n")

	if got := r.Keys(); len(got) != 0 {
		t.Errorf("Keys() = %v, want empty", got)
	}
	if got := r.Owner(lookupIn(nil)); got != "someone" {
		t.Errorf("Owner() = %q, want someone", got)
	}
}

func manyRules(n int) string {
	var b strings.Builder
	b.WriteString("version: 1\nrules:\n")
	for range n {
		b.WriteString("  - {owner: o, match: {k: [v]}}\n")
	}
	return b.String()
}

func TestLoad_RuleLimit(t *testing.T) {
	if _, err := Load(strings.NewReader(manyRules(maxRules))); err != nil {
		t.Errorf("Load(%d rules) error = %v", maxRules, err)
	}
	_, err := Load(strings.NewReader(manyRules(maxRules + 1)))
	if err == nil || !strings.Contains(err.Error(), "10000") {
		t.Errorf("Load(%d rules) error = %v, want limit error", maxRules+1, err)
	}
}

func TestLoad_RejectsInvalidFiles(t *testing.T) {
	const ok = "  - owner: ok\n    match: {k: [v]}\n"
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{"future version", "version: 2\nrules: []\n", []string{"version 2"}},
		{"fractional version", "version: 1.9\nrules: []\n", []string{"line 1", "`1.9` is not an integer"}},
		{"missing version", "rules: []\n", []string{"version 0"}},
		{"empty owner", "version: 1\nrules:\n" + ok + "  - owner: \"\"\n    match: {k: [v]}\n", []string{"rule 2", "owner"}},
		{"blank owner", "version: 1\nrules:\n  - owner: \"  \"\n    match: {k: [v]}\n", []string{"rule 1", "owner"}},
		{"missing owner", "version: 1\nrules:\n  - match: {k: [v]}\n", []string{"rule 1", "owner"}},
		{"missing match", "version: 1\nrules:\n" + ok + ok + "  - owner: a\n", []string{"rule 3", "match"}},
		{"empty match", "version: 1\nrules:\n  - owner: a\n    match: {}\n", []string{"rule 1", "match"}},
		{"empty pattern list", "version: 1\nrules:\n  - owner: a\n    match: {k: []}\n", []string{"rule 1", `"k"`, "no patterns"}},
		{"null pattern list", "version: 1\nrules:\n  - owner: a\n    match: {k: ~}\n", []string{"rule 1", `"k"`, "no patterns"}},
		{"empty pattern", "version: 1\nrules:\n  - owner: a\n    match: {k: [v, \"\"]}\n", []string{"rule 1", `"k"`, "empty pattern"}},
		{"empty key", "version: 1\nrules:\n  - owner: a\n    match: {\"\": [v]}\n", []string{"rule 1", "empty key"}},
		{"pattern is not a list", "version: 1\nrules:\n  - owner: a\n    match: {k: v}\n", []string{"attribution rules"}},
		{"unknown top-level key", "version: 1\nteams: []\n", []string{"teams"}},
		{"unknown rule key", "version: 1\nrules:\n  - owner: a\n    match: {k: [v]}\n    priority: 1\n", []string{"priority"}},
		{"duplicate match key", "version: 1\nrules:\n  - owner: a\n    match:\n      k: [v]\n      k: [w]\n", []string{"attribution rules"}},
		{"alias", "version: 1\nrules:\n  - owner: a\n    match: {k: &p [x, y]}\n  - owner: b\n    match: {j: *p}\n", []string{"line 6", "aliases"}},
		{"merge key", "version: 1\nbase: &b {owner: a}\nrules:\n  - <<: *b\n    match: {k: [v]}\n", []string{"aliases"}},
		{"multiple documents", "version: 1\n---\nversion: 1\n", []string{"multiple"}},
		{"malformed second document", "version: 1\n---\nversion: [\n", []string{"after the first document"}},
		{"empty input", "", []string{"empty"}},
		{"long owner", "version: 1\nrules:\n" + ok + "  - owner: " + strings.Repeat("o", 1025) + "\n    match: {k: [v]}\n",
			[]string{"rule 2", "owner", "1025 bytes", "limit of 1024"}},
		{"long default", "version: 1\ndefault: " + strings.Repeat("d", 1025) + "\nrules: []\n", []string{"default", "1025 bytes", "limit of 1024"}},
		{"syntax error", "version: [\n", []string{"attribution rules"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Act
			r, err := Load(strings.NewReader(tt.src))

			// Assert
			if err == nil {
				t.Fatalf("Load() = %v, want error containing %q", r, tt.want)
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
		})
	}
}

func TestLoad_SizeLimit(t *testing.T) {
	src := "version: 1\n#" + strings.Repeat("x", maxFileBytes) + "\n"

	_, err := Load(strings.NewReader(src))

	if err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Errorf("Load() error = %v, want size error", err)
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestLoad_WrapsReadError(t *testing.T) {
	boom := errors.New("boom")

	_, err := Load(failingReader{boom})

	if !errors.Is(err, boom) {
		t.Errorf("Load() error = %v, want it to wrap %v", err, boom)
	}
}

func FuzzLoad(f *testing.F) {
	f.Add(sampleRules)
	f.Add(manyRules(3))
	f.Add("version: 1\nrules:\n  - owner: a\n    match: {k: [\"*x*\", \"\"]}\n")
	f.Fuzz(func(t *testing.T, src string) {
		r, err := Load(strings.NewReader(src))
		if err != nil {
			return
		}
		if keys := r.Keys(); !slices.IsSorted(keys) {
			t.Errorf("Keys() = %q is not sorted", keys)
		}
		r.Owner(func(key string) string { return key })
	})
}
