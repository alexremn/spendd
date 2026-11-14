package attribution

import "strings"

// attribution.go and pattern.go, with their tests, are copied unchanged from cardinalityd
// (internal/attribution at commit 6dbe4bc), so that both tools read the same teams.yaml.
// Keep them identical and put what only spendd needs in this file.

// Unassigned is the team of a resource that no rule matches when the file names no default.
const Unassigned = "(unassigned)"

// The resource attributes spendd keeps, and so the only keys a rule can match on.
const (
	KeyServiceName      = "service.name"
	KeyServiceNamespace = "service.namespace"
	KeyK8sNamespace     = "k8s.namespace.name"
	KeyEnvironment      = "deployment.environment.name"
)

// ResourceKeys lists them in display order.
var ResourceKeys = []string{KeyServiceName, KeyServiceNamespace, KeyK8sNamespace, KeyEnvironment}

// Team is Owner that also reports whether the resource was assigned to a team. Without a
// matching rule it is not, and the team is the file's default, or Unassigned when the
// default is missing or blank. A rule whose owner is Unassigned leaves its matches
// unassigned on purpose. Nil rules match nothing.
func (r *Rules) Team(lookup func(key string) string) (team string, assigned bool) {
	if r == nil {
		return Unassigned, false
	}
	for i := range r.rules {
		if r.rules[i].matches(lookup) {
			return r.rules[i].owner, r.rules[i].owner != Unassigned
		}
	}
	if strings.TrimSpace(r.fallback) == "" {
		return Unassigned, false
	}
	return r.fallback, false
}
