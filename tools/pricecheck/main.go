// Command pricecheck compares the embedded price table with LiteLLM's community-maintained price
// list and reports every rate that disagrees. It never edits the table: check each difference on
// the provider's pricing page (the entry's source), fix prices.yaml by hand and bump its version.
//
// Exit codes: 0 no rate disagrees, 1 at least one does, 2 the check could not run.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/alexremn/spendd/internal/pricing"
)

const (
	tablePath = "internal/pricing/prices.yaml"
	feedURL   = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"
	maxFeed   = 64 << 20 // the list is about 6 MiB
)

type tableEntry struct {
	Provider      string `yaml:"provider"`
	Model         string `yaml:"model"`
	EffectiveFrom string `yaml:"effective_from"`
	Input         string `yaml:"input"`
	Output        string `yaml:"output"`
	CacheRead     string `yaml:"cache_read"`
	CacheWrite    string `yaml:"cache_write"`
	CacheWrite1h  string `yaml:"cache_write_1h"`
}

// feedEntry is one model in LiteLLM's list; its rates are USD per token.
type feedEntry struct {
	Provider   string      `json:"litellm_provider"`
	Input      json.Number `json:"input_cost_per_token"`
	Output     json.Number `json:"output_cost_per_token"`
	CacheRead  json.Number `json:"cache_read_input_token_cost"`
	CacheWrite json.Number `json:"cache_creation_input_token_cost"`
	// CacheWrite1h is the rate for writes to Anthropic's 1-hour cache.
	CacheWrite1h json.Number `json:"cache_creation_input_token_cost_above_1hr"`
}

type result struct {
	compared int
	diffs    []string // "provider/model rate: table X, LiteLLM Y", per 1M tokens
	missing  []string // provider/model with no entry of that provider in the feed
}

func compare(table, feed []byte) (result, error) {
	var tbl struct {
		Models []tableEntry `yaml:"models"`
	}
	if err := yaml.Unmarshal(table, &tbl); err != nil {
		return result{}, fmt.Errorf("price table: %w", err)
	}
	var models map[string]json.RawMessage
	if err := json.Unmarshal(feed, &models); err != nil {
		return result{}, fmt.Errorf("LiteLLM list: %w", err)
	}
	million := big.NewRat(1_000_000, 1)
	var r result
	for _, e := range tbl.Models {
		if e.EffectiveFrom != "" {
			continue // ponytail: a dated entry is price history; the feed only knows today's price
		}
		name := e.Provider + "/" + e.Model
		raw, ok := models[e.Model]
		var f feedEntry
		if ok {
			if err := json.Unmarshal(raw, &f); err != nil {
				return result{}, fmt.Errorf("LiteLLM list: %s: %w", e.Model, err)
			}
		}
		if !ok || f.Provider != e.Provider {
			r.missing = append(r.missing, name)
			continue
		}
		r.compared++
		for _, rate := range []struct {
			name, table string
			feed        json.Number
		}{
			{"input", e.Input, f.Input},
			{"output", e.Output, f.Output},
			{"cache_read", e.CacheRead, f.CacheRead},
			{"cache_write", e.CacheWrite, f.CacheWrite},
			{"cache_write_1h", e.CacheWrite1h, f.CacheWrite1h},
		} {
			if rate.table == "" || rate.feed == "" {
				continue // a rate one side leaves out is not a disagreement
			}
			want, ok := new(big.Rat).SetString(rate.table)
			got, ok2 := new(big.Rat).SetString(rate.feed.String())
			if !ok || !ok2 {
				return result{}, fmt.Errorf("%s %s: unreadable rate (table %q, LiteLLM %q)", name, rate.name, rate.table, rate.feed)
			}
			if got.Mul(got, million).Cmp(want) != 0 {
				r.diffs = append(r.diffs, fmt.Sprintf("%s %s: table %s, LiteLLM %s",
					name, rate.name, pricing.Decimal(want), pricing.Decimal(got)))
			}
		}
	}
	if r.compared == 0 {
		return result{}, fmt.Errorf("no model of the price table is in LiteLLM's list: has its format changed?")
	}
	return r, nil
}

func fetch(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxFeed))
}

func run() (disagree bool, err error) {
	table, err := os.ReadFile(tablePath)
	if err != nil {
		return false, err
	}
	feed, err := fetch(context.Background(), feedURL)
	if err != nil {
		return false, fmt.Errorf("fetch LiteLLM list: %w", err)
	}
	r, err := compare(table, feed)
	if err != nil {
		return false, err
	}
	fmt.Printf("%s: %d models compared with %s\n", tablePath, r.compared, feedURL)
	if len(r.missing) > 0 {
		fmt.Printf("Not in LiteLLM's list, not compared: %s\n", strings.Join(r.missing, ", "))
	}
	if len(r.diffs) == 0 {
		fmt.Println("No rate disagrees.")
		return false, nil
	}
	fmt.Println("Rates that disagree (USD per 1M tokens):")
	for _, d := range r.diffs {
		fmt.Println("  " + d)
	}
	fmt.Println("Check each on the provider's pricing page (the entry's source); LiteLLM can be wrong too.")
	fmt.Println("Fix prices.yaml by hand and bump its version.")
	return true, nil
}

func main() {
	disagree, err := run()
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "pricecheck:", err)
		os.Exit(2)
	case disagree:
		os.Exit(1)
	}
}
