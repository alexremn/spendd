package attribution

import "strings"

// attribution.go and its test are copied from cardinalityd (internal/attribution at commit
// b3171ff), with internal/glob and internal/strictyaml, so that both tools read the same
// teams.yaml. Keep them identical and put what only spendd needs in this file. They differ
// from cardinalityd only where cardinalityd imports its own packages:
//   - the module path in the imports;
//   - checkOwner uses maxNameBytes below instead of source.MaxNameBytes, and formats numbers
//     with %d instead of output.Count, so its test expects "1025 bytes" for "1,025 bytes".

// maxNameBytes is the longest owner a rule may name: cardinalityd's source.MaxNameBytes.
const maxNameBytes = 1024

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
