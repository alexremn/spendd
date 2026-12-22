// Package pricing holds the versioned price table and exact cost arithmetic.
package pricing

import (
	_ "embed"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/alexremn/spendd/internal/strictyaml"
)

// TokenType is a separately billed kind of token.
type TokenType string

const (
	Input      TokenType = "input"       // uncached input
	CacheRead  TokenType = "cache_read"  // input served from a provider cache
	CacheWrite TokenType = "cache_write" // input written to a provider cache, other than below
	// CacheWrite1h is input written to Anthropic's 1-hour cache, which costs more.
	CacheWrite1h TokenType = "cache_write_1h"
	Output       TokenType = "output"    // output excluding reasoning
	Reasoning    TokenType = "reasoning" // reasoning / thinking output
)

// TokenTypes lists every token type in display order.
var TokenTypes = []TokenType{Input, CacheRead, CacheWrite, CacheWrite1h, Output, Reasoning}

// Entry is the price of one model from EffectiveFrom on.
type Entry struct {
	Provider      string
	Model         string
	EffectiveFrom time.Time // zero means "always"
	Source        string
	// LongContextOver is the prompt size in tokens above which the provider charges more
	// than these rates, 0 when it does not.
	LongContextOver int64
	rates           map[TokenType]*big.Rat // USD per 1M tokens
}

// Rate returns the USD price per 1M tokens of type t. Reasoning falls back to the output
// rate because providers bill reasoning tokens as output; nothing else falls back.
func (e *Entry) Rate(t TokenType) (*big.Rat, bool) {
	r, ok := e.rates[t]
	if !ok && t == Reasoning {
		r, ok = e.rates[Output]
	}
	if !ok {
		return nil, false
	}
	return new(big.Rat).Set(r), true // a copy: the table stays immutable
}

// IsFor reports whether the entry was written for exactly this model name, as opposed to
// being found through BaseModel.
func (e *Entry) IsFor(model string) bool { return e.Model == normalize(model) }

// Ref identifies the entry in outputs, e.g. "openai/gpt-4o@2026-01-01".
func (e *Entry) Ref() string {
	ref := e.Provider + "/" + e.Model
	if !e.EffectiveFrom.IsZero() {
		ref += "@" + e.EffectiveFrom.Format(time.DateOnly)
	}
	return ref
}

// Table is an immutable set of price entries.
type Table struct {
	Version    string
	VerifiedOn string
	entries    map[string][]*Entry // provider/model -> entries, newest EffectiveFrom first
}

//go:embed prices.yaml
var embedded []byte

// Default returns the price table embedded in the binary.
func Default() (*Table, error) {
	t, err := Parse(embedded)
	if err != nil {
		return nil, fmt.Errorf("embedded price table: %w", err)
	}
	return t, nil
}

type fileEntry struct {
	Provider        string   `yaml:"provider"`
	Model           string   `yaml:"model"`
	EffectiveFrom   day      `yaml:"effective_from"`
	Input           *decimal `yaml:"input"`
	Output          *decimal `yaml:"output"`
	CacheRead       *decimal `yaml:"cache_read"`
	CacheWrite      *decimal `yaml:"cache_write"`
	CacheWrite1h    *decimal `yaml:"cache_write_1h"`
	Reasoning       *decimal `yaml:"reasoning"`
	LongContextOver int64    `yaml:"long_context_over"`
	Source          string   `yaml:"source"`
}

type file struct {
	Version    string      `yaml:"version"`
	VerifiedOn string      `yaml:"verified_on"`
	Currency   string      `yaml:"currency"`
	Unit       string      `yaml:"unit"`
	Models     []fileEntry `yaml:"models"`
}

// maxRate is the highest price accepted, in USD per 1M tokens: far above any list price, so
// that a typo of a few digits is refused rather than priced.
var maxRate = big.NewRat(10_000, 1)

// Parse reads a price table. Unknown fields, YAML aliases, a second document, non-USD
// currencies, malformed or implausible prices and duplicate entries are errors: a price table
// that is silently half-read is worse than none. Errors never quote the table's text.
func Parse(data []byte) (*Table, error) {
	var f file
	if err := strictyaml.Decode(data, &f); err != nil {
		return nil, fmt.Errorf("parse price table: %w", err)
	}
	if strings.TrimSpace(f.Version) == "" {
		return nil, errors.New("price table: version is required")
	}
	if f.Currency != "USD" {
		return nil, errors.New("price table: currency must be USD")
	}
	if f.Unit != "per_1m_tokens" {
		return nil, errors.New("price table: unit must be per_1m_tokens")
	}
	if len(f.Models) == 0 {
		return nil, errors.New("price table: no models")
	}

	t := &Table{Version: f.Version, VerifiedOn: f.VerifiedOn, entries: map[string][]*Entry{}}
	for i, fe := range f.Models {
		e, err := fe.entry()
		if err != nil {
			return nil, fmt.Errorf("price table: models[%d]: %w", i, err)
		}
		k := key(e.Provider, e.Model)
		for _, other := range t.entries[k] {
			if other.EffectiveFrom.Equal(e.EffectiveFrom) {
				return nil, fmt.Errorf("price table: models[%d]: duplicate entry: an earlier one has the same provider, model and effective_from", i)
			}
		}
		t.entries[k] = append(t.entries[k], e)
	}
	t.sort()
	return t, nil
}

func (fe fileEntry) entry() (*Entry, error) {
	e := &Entry{
		Provider:        normalize(fe.Provider),
		Model:           normalize(fe.Model),
		EffectiveFrom:   fe.EffectiveFrom.Time,
		Source:          fe.Source,
		LongContextOver: fe.LongContextOver,
		rates:           map[TokenType]*big.Rat{},
	}
	if e.Provider == "" || e.Model == "" {
		return nil, errors.New("provider and model are required")
	}
	if e.LongContextOver < 0 {
		return nil, errors.New("long_context_over is negative")
	}
	for t, d := range map[TokenType]*decimal{
		Input: fe.Input, Output: fe.Output, CacheRead: fe.CacheRead,
		CacheWrite: fe.CacheWrite, CacheWrite1h: fe.CacheWrite1h, Reasoning: fe.Reasoning,
	} {
		if d == nil {
			continue
		}
		if d.Cmp(maxRate) > 0 {
			return nil, fmt.Errorf("%s price is above %s USD per 1M tokens", t, Decimal(maxRate))
		}
		e.rates[t] = d.Rat
	}
	if len(e.rates) == 0 {
		return nil, errors.New("no prices")
	}
	return e, nil
}

// Merge returns a new table with the entries of over layered on top of t. When over has an
// undated entry for a provider and model, its entries replace all of t's for that model:
// a price for all dates must not lose to a dated one in t. Otherwise an entry with the same
// provider, model and effective date replaces the one in t and the others are kept.
func (t *Table) Merge(over *Table) *Table {
	out := &Table{
		Version:    t.Version + "+" + over.Version,
		VerifiedOn: t.VerifiedOn,
		entries:    map[string][]*Entry{},
	}
	for k, es := range t.entries {
		out.entries[k] = append([]*Entry(nil), es...)
	}
	for k, es := range over.entries {
		if slices.ContainsFunc(es, func(e *Entry) bool { return e.EffectiveFrom.IsZero() }) {
			out.entries[k] = append([]*Entry(nil), es...)
			continue
		}
		for _, e := range es {
			replaced := false
			for i, old := range out.entries[k] {
				if old.EffectiveFrom.Equal(e.EffectiveFrom) {
					out.entries[k][i] = e
					replaced = true
				}
			}
			if !replaced {
				out.entries[k] = append(out.entries[k], e)
			}
		}
	}
	out.sort()
	return out
}

func (t *Table) sort() {
	for _, es := range t.entries {
		sort.SliceStable(es, func(i, j int) bool { return es[i].EffectiveFrom.After(es[j].EffectiveFrom) })
	}
}

// snapshotSuffix is a trailing snapshot date from 2000 on: "-20250929", "-2025-08-07" or,
// as Vertex AI names Claude models, "@20250929". Other trailing digits are part of the name.
var snapshotSuffix = regexp.MustCompile(`(-20\d\d(0[1-9]|1[0-2])(0[1-9]|[12]\d|3[01])|-20\d\d-(0[1-9]|1[0-2])-(0[1-9]|[12]\d|3[01])|@20\d\d(0[1-9]|1[0-2])(0[1-9]|[12]\d|3[01]))$`)

// BaseModel returns the model name in lower case without a trailing snapshot date
// ("-20250929", "-2025-08-07", "@20250929"): the name providers use for the undated model.
func BaseModel(model string) string {
	return snapshotSuffix.ReplaceAllString(normalize(model), "")
}

// Lookup finds the price of a model on a day (UTC). An exact model match is preferred;
// otherwise the entry of its BaseModel is used, and Entry.IsFor tells the two apart.
// Among matches the latest entry effective on or before day wins.
func (t *Table) Lookup(provider, model string, day time.Time) (*Entry, bool) {
	provider, model = normalize(provider), normalize(model)
	candidates := []string{model}
	if base := BaseModel(model); base != model {
		candidates = append(candidates, base)
	}
	for _, m := range candidates {
		for _, e := range t.entries[key(provider, m)] {
			if !e.EffectiveFrom.After(day) {
				return e, true
			}
		}
	}
	return nil, false
}

var million = big.NewRat(1_000_000, 1)

// Cost returns tokens × (USD per 1M tokens) ÷ 1M, exactly.
func Cost(tokens int64, ratePerMillion *big.Rat) *big.Rat {
	c := new(big.Rat).SetInt64(tokens)
	c.Mul(c, ratePerMillion)
	return c.Quo(c, million)
}

// Decimal renders r exactly as a decimal string without trailing zeros ("12.5", "0").
// Every amount spendd produces is a decimal fraction, so its expansion terminates; a
// fraction that does not terminate is rounded to 18 places.
func Decimal(r *big.Rat) string {
	places, exact := decimalPlaces(r.Denom())
	if !exact {
		places = 18
	}
	s := r.FloatString(places)
	if places > 0 {
		s = strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// decimalPlaces returns how many places den needs as a decimal fraction: a reduced
// fraction terminates exactly when its denominator is 2^a·5^b, after max(a, b) places.
func decimalPlaces(den *big.Int) (places int, exact bool) {
	rest := new(big.Int).Set(den)
	for _, prime := range []int64{2, 5} {
		p, n, mod := big.NewInt(prime), 0, new(big.Int)
		for {
			q, m := new(big.Int).QuoRem(rest, p, mod)
			if m.Sign() != 0 {
				break
			}
			rest, n = q, n+1
		}
		places = max(places, n)
	}
	return places, rest.Cmp(big.NewInt(1)) == 0
}

func key(provider, model string) string { return provider + "/" + model }

func normalize(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

var plainDecimal = regexp.MustCompile(`^\d+(\.\d+)?$`)

// ParseDecimal parses a plain non-negative decimal ("0.075") exactly. Signs, exponents and
// fractions are rejected.
func ParseDecimal(s string) (*big.Rat, error) {
	s = strings.TrimSpace(s)
	if !plainDecimal.MatchString(s) {
		return nil, fmt.Errorf("invalid amount %q: want a plain non-negative decimal", s)
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("invalid amount %q", s)
	}
	return r, nil
}

// decimal is a price read from the raw YAML scalar, so 0.1 stays exactly 0.1.
type decimal struct{ *big.Rat }

func (d *decimal) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: price must be a number", n.Line)
	}
	r, err := ParseDecimal(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: price must be a plain non-negative decimal", n.Line)
	}
	d.Rat = r
	return nil
}

// day is a YYYY-MM-DD date in UTC.
type day struct{ time.Time }

func (d *day) UnmarshalYAML(n *yaml.Node) error {
	t, err := time.Parse(time.DateOnly, strings.TrimSpace(n.Value))
	if err != nil {
		return fmt.Errorf("line %d: effective_from must be YYYY-MM-DD", n.Line)
	}
	d.Time = t
	return nil
}
