// Package attribution maps resource attributes to teams using teams.yaml.
//
// The file format is spendd's own. It is meant to converge with cardinalityd's teams.yaml;
// this package is the only place that knows the format.
package attribution

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"

	"go.yaml.in/yaml/v3"
)

// Unassigned is the team of a resource that no rule matches.
const Unassigned = "(unassigned)"

// The resource attributes a matcher may use.
const (
	KeyServiceName      = "service.name"
	KeyServiceNamespace = "service.namespace"
	KeyK8sNamespace     = "k8s.namespace.name"
	KeyEnvironment      = "deployment.environment.name"
)

// Keys lists them in display order.
var Keys = []string{KeyServiceName, KeyServiceNamespace, KeyK8sNamespace, KeyEnvironment}

type file struct {
	Version int `yaml:"version"`
	Teams   []struct {
		Name  string              `yaml:"name"`
		Match []map[string]string `yaml:"match"`
	} `yaml:"teams"`
}

type team struct {
	name     string
	matchers []map[string]string // OR of (AND of key -> glob)
}

// Resolver assigns teams. The zero value and nil assign Unassigned to everything.
type Resolver struct {
	teams []team
}

// Parse reads and validates a teams.yaml document.
func Parse(data []byte) (*Resolver, error) {
	var f file
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse teams file: %w", err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("teams file: version must be 1, got %d", f.Version)
	}

	allowed := map[string]bool{}
	for _, k := range Keys {
		allowed[k] = true
	}
	seen := map[string]bool{}
	r := &Resolver{}
	for i, t := range f.Teams {
		if t.Name == "" {
			return nil, fmt.Errorf("teams file: teams[%d]: name is required", i)
		}
		if t.Name == Unassigned {
			return nil, fmt.Errorf("teams file: team name %q is reserved", Unassigned)
		}
		if seen[t.Name] {
			return nil, fmt.Errorf("teams file: duplicate team %q", t.Name)
		}
		seen[t.Name] = true
		if len(t.Match) == 0 {
			return nil, fmt.Errorf("teams file: team %q has no match rules", t.Name)
		}
		for j, m := range t.Match {
			if len(m) == 0 {
				return nil, fmt.Errorf("teams file: team %q: match[%d] is empty and would match everything", t.Name, j)
			}
			for k, pattern := range m {
				if !allowed[k] {
					return nil, fmt.Errorf("teams file: team %q: unknown attribute %q (allowed: %v)", t.Name, k, Keys)
				}
				if pattern == "" {
					return nil, fmt.Errorf("teams file: team %q: empty pattern for %q", t.Name, k)
				}
				if _, err := path.Match(pattern, ""); err != nil {
					return nil, fmt.Errorf("teams file: team %q: bad pattern %q for %q", t.Name, pattern, k)
				}
			}
		}
		r.teams = append(r.teams, team{name: t.Name, matchers: t.Match})
	}
	return r, nil
}

// Team returns the first team, in file order, with a matcher whose every pattern matches
// attrs, or Unassigned.
func (r *Resolver) Team(attrs map[string]string) string {
	if r == nil {
		return Unassigned
	}
	for _, t := range r.teams {
		for _, m := range t.matchers {
			if matches(m, attrs) {
				return t.name
			}
		}
	}
	return Unassigned
}

func matches(matcher, attrs map[string]string) bool {
	for k, pattern := range matcher {
		// Patterns were validated in Parse, so the error is always nil here.
		if ok, _ := path.Match(pattern, attrs[k]); !ok {
			return false
		}
	}
	return true
}
