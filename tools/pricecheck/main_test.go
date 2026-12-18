package main

import (
	"slices"
	"testing"
)

func TestCompareReportsOnlyRatesThatDisagree(t *testing.T) {
	table := []byte(`version: "x"
models:
  - {provider: anthropic, model: claude-fable-5, input: 10, output: 50, cache_read: 0.25, cache_write: 12.50, cache_write_1h: 20}
  - {provider: anthropic, model: claude-sonnet-5-5, input: 2, output: 10, cache_read: 0.10, cache_write: 2.50, cache_write_1h: 4}
  - {provider: openai, model: gpt-6-sol, input: 2, output: 10, cache_read: 0.2}
  - {provider: openai, model: gpt-4o, input: 2.5, output: 10}
  - {provider: anthropic, model: claude-opus-4, input: 15, output: 75}
  - {provider: anthropic, model: claude-opus-5, effective_from: 2026-01-01, input: 99, output: 99}
`)
	feed := []byte(`{
  "sample_spec": {"litellm_provider": "one of the providers", "input_cost_per_token": 0.0},
  "claude-fable-5": {"litellm_provider": "anthropic", "input_cost_per_token": 1e-05, "output_cost_per_token": 5e-05,
    "cache_read_input_token_cost": 1e-06, "cache_creation_input_token_cost": 1.25e-05,
    "cache_creation_input_token_cost_above_1hr": 2.5e-05},
  "claude-sonnet-5-5": {"litellm_provider": "anthropic", "input_cost_per_token": 2e-06, "output_cost_per_token": 1e-05,
    "cache_read_input_token_cost": 1e-07, "cache_creation_input_token_cost": 2.5e-06,
    "cache_creation_input_token_cost_above_1hr": 4e-06},
  "gpt-6-sol": {"litellm_provider": "openai", "input_cost_per_token": 2e-06, "output_cost_per_token": 1e-05,
    "cache_read_input_token_cost": 2e-07, "cache_creation_input_token_cost": 2.5e-06},
  "gpt-4o": {"litellm_provider": "azure", "input_cost_per_token": 5e-06, "output_cost_per_token": 1.5e-05},
  "claude-opus-5": {"litellm_provider": "anthropic", "input_cost_per_token": 5e-06, "output_cost_per_token": 2.5e-05}
}`)

	r, err := compare(table, feed)
	if err != nil {
		t.Fatal(err)
	}

	// fable-5's cache_read and cache_write_1h differ; sonnet matches; gpt-6-sol has no cache_write in the table, so
	// the feed's is not compared; gpt-4o is another provider's entry in the feed; dated entries
	// are history the feed cannot speak for.
	if want := []string{
		"anthropic/claude-fable-5 cache_read: table 0.25, LiteLLM 1",
		"anthropic/claude-fable-5 cache_write_1h: table 20, LiteLLM 25",
	}; !slices.Equal(r.diffs, want) {
		t.Errorf("diffs = %q, want %q", r.diffs, want)
	}
	if want := []string{"openai/gpt-4o", "anthropic/claude-opus-4"}; !slices.Equal(r.missing, want) {
		t.Errorf("missing = %q, want %q", r.missing, want)
	}
	if r.compared != 3 {
		t.Errorf("compared = %d, want 3", r.compared)
	}
}

// A feed the check cannot read must fail the run, never pass it with nothing compared.
func TestCompareRefusesAFeedItCannotRead(t *testing.T) {
	table := []byte("models:\n  - {provider: openai, model: gpt-4o, input: 2.5, output: 10}\n")
	for name, feed := range map[string]string{
		"rate of another type": `{"gpt-4o": {"litellm_provider": "openai", "input_cost_per_token": {"usd": 2.5e-06}}}`,
		"nothing matches":      `{"gpt-4o": {"provider": "openai", "input_cost_per_token": 2.5e-06}}`,
		"not a map of models":  `[]`,
	} {
		if _, err := compare(table, []byte(feed)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
