package attribution

import (
	"strings"
	"testing"
)

func TestTeam(t *testing.T) {
	const rules = `version: 1
rules:
  - owner: payments
    match:
      k8s.namespace.name: ["payments-*"]
  - owner: payments
    match:
      service.name: [checkout-api]
      deployment.environment.name: [prod]
  - owner: (unassigned)
    match:
      service.name: [scratch]
  - owner: platform
    match:
      service.name: ["*"]
      deployment.environment.name: [prod]
`
	tests := []struct {
		name         string
		rules        string
		attrs        map[string]string
		wantTeam     string
		wantAssigned bool
	}{
		{"first rule", rules, map[string]string{KeyK8sNamespace: "payments-eu"}, "payments", true},
		{"second rule for the same owner", rules,
			map[string]string{KeyServiceName: "checkout-api", KeyEnvironment: "prod"}, "payments", true},
		{"every key of a rule must match", rules,
			map[string]string{KeyServiceName: "checkout-api", KeyEnvironment: "dev"}, Unassigned, false},
		{"later rule", rules, map[string]string{KeyServiceName: "search", KeyEnvironment: "prod"}, "platform", true},
		{"a star does not match a missing attribute", rules, map[string]string{KeyEnvironment: "prod"}, Unassigned, false},
		{"no match without a default", rules, map[string]string{KeyServiceName: "lab"}, Unassigned, false},
		{"no match with a default", "default: shared\n" + rules, map[string]string{KeyServiceName: "lab"}, "shared", false},
		{"a blank default is no default", "default: \"  \"\n" + rules, map[string]string{KeyServiceName: "lab"}, Unassigned, false},
		{"a rule naming the default owner still assigns", "default: platform\n" + rules,
			map[string]string{KeyServiceName: "search", KeyEnvironment: "prod"}, "platform", true},
		{"a rule can leave its matches unassigned", "default: shared\n" + rules,
			map[string]string{KeyServiceName: "scratch", KeyEnvironment: "prod"}, Unassigned, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := Load(strings.NewReader(tt.rules))
			if err != nil {
				t.Fatal(err)
			}
			team, assigned := r.Team(func(key string) string { return tt.attrs[key] })
			if team != tt.wantTeam || assigned != tt.wantAssigned {
				t.Errorf("Team = %q, %v; want %q, %v", team, assigned, tt.wantTeam, tt.wantAssigned)
			}
		})
	}
}

func TestTeamWithoutRules(t *testing.T) {
	var r *Rules
	team, assigned := r.Team(func(string) string { return "x" })
	if team != Unassigned || assigned {
		t.Errorf("nil rules: Team = %q, %v; want %q, false", team, assigned, Unassigned)
	}
}
