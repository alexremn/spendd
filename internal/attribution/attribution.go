// Package attribution assigns an owner to an item described by key/value
// pairs, using ordered rules read from a YAML file.
package attribution

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/alexremn/spendd/internal/glob"
	"github.com/alexremn/spendd/internal/strictyaml"
)

const (
	supportedVersion = 1
	maxFileBytes     = 1 << 20
	maxRules         = 10_000
)

// Rules is a validated, ordered list of ownership rules.
type Rules struct {
	rules    []rule
	fallback string
	keys     []string
}

type rule struct {
	owner string
	conds []cond // ascending by key
}

// cond holds when the item's value for key matches any of the patterns.
type cond struct {
	key      string
	patterns []glob.Pattern
}

type fileDoc struct {
	Version strictyaml.Int `yaml:"version"`
	Default string         `yaml:"default"`
	Rules   []ruleDoc      `yaml:"rules"`
}

type ruleDoc struct {
	Owner string              `yaml:"owner"`
	Match map[string][]string `yaml:"match"`
}

// Load reads and validates a rules file of at most 1 MiB.
func Load(r io.Reader) (*Rules, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read attribution rules: %w", err)
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("attribution rules exceed %d bytes", maxFileBytes)
	}
	var doc fileDoc
	if err := strictyaml.Decode(data, &doc); err != nil {
		return nil, fmt.Errorf("attribution rules: %w", err)
	}
	if doc.Version != supportedVersion {
		return nil, fmt.Errorf("attribution rules: version %d is not supported, want %d", doc.Version, supportedVersion)
	}
	if len(doc.Rules) > maxRules {
		return nil, fmt.Errorf("attribution rules: %d rules exceed the limit of %d", len(doc.Rules), maxRules)
	}
	if err := checkOwner(doc.Default); err != nil {
		return nil, fmt.Errorf("attribution rules: default: %w", err)
	}
	out := &Rules{rules: make([]rule, 0, len(doc.Rules)), fallback: doc.Default}
	keys := make(map[string]struct{})
	for i := range doc.Rules {
		rl, err := compileRule(&doc.Rules[i])
		if err != nil {
			return nil, fmt.Errorf("attribution rules: rule %d: %w", i+1, err)
		}
		for _, c := range rl.conds {
			keys[c.key] = struct{}{}
		}
		out.rules = append(out.rules, rl)
	}
	out.keys = slices.Sorted(maps.Keys(keys))
	return out, nil
}

func compileRule(d *ruleDoc) (rule, error) {
	if strings.TrimSpace(d.Owner) == "" {
		return rule{}, errors.New("owner must not be empty")
	}
	if err := checkOwner(d.Owner); err != nil {
		return rule{}, fmt.Errorf("owner: %w", err)
	}
	if len(d.Match) == 0 {
		return rule{}, errors.New("match must not be empty")
	}
	keys := slices.Sorted(maps.Keys(d.Match))
	conds := make([]cond, 0, len(keys))
	for _, key := range keys {
		if key == "" {
			return rule{}, errors.New("match has an empty key")
		}
		patterns := d.Match[key]
		if len(patterns) == 0 {
			return rule{}, fmt.Errorf("match key %q has no patterns", key)
		}
		c := cond{key: key, patterns: make([]glob.Pattern, 0, len(patterns))}
		for _, p := range patterns {
			if p == "" {
				return rule{}, fmt.Errorf("match key %q has an empty pattern", key)
			}
			c.patterns = append(c.patterns, glob.Compile(p))
		}
		conds = append(conds, c)
	}
	return rule{owner: d.Owner, conds: conds}, nil
}

// checkOwner refuses an owner longer than a name of a report may be: a
// report built with these rules could not be read back.
func checkOwner(owner string) error {
	if len(owner) > maxNameBytes {
		return fmt.Errorf("%d bytes long, more than the limit of %d", len(owner), maxNameBytes)
	}
	return nil
}

// Owner returns the owner of the item whose values are returned by lookup.
// lookup returns "" for a key the item does not have.
func (r *Rules) Owner(lookup func(key string) string) string {
	if r == nil {
		return ""
	}
	// ponytail: rules are scanned in order for every item; index them by key
	// and literal value if rule files grow to thousands of entries.
	for i := range r.rules {
		if r.rules[i].matches(lookup) {
			return r.rules[i].owner
		}
	}
	return r.fallback
}

func (rl *rule) matches(lookup func(key string) string) bool {
	for i := range rl.conds {
		if !rl.conds[i].matches(lookup(rl.conds[i].key)) {
			return false
		}
	}
	return true
}

// matches treats an empty value as absent, so not even "*" matches it.
func (c *cond) matches(value string) bool {
	if value == "" {
		return false
	}
	for i := range c.patterns {
		if c.patterns[i].Match(value) {
			return true
		}
	}
	return false
}

// Keys returns every key the rules reference, ascending.
func (r *Rules) Keys() []string {
	if r == nil {
		return nil
	}
	return slices.Clone(r.keys)
}
