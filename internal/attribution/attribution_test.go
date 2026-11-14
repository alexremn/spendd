package attribution

import (
	"strings"
	"testing"
)

const doc = `
version: 1
teams:
  - name: payments
    match:
      - k8s.namespace.name: "payments-*"
      - service.name: checkout-api
        deployment.environment.name: prod
  - name: platform
    match:
      - service.namespace: infra
      - service.name: "*"
        deployment.environment.name: prod
`

func TestTeam(t *testing.T) {
	r, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		attrs map[string]string
		want  string
	}{
		{"glob on namespace", map[string]string{"k8s.namespace.name": "payments-eu"}, "payments"},
		{"glob needs the full value to match", map[string]string{"k8s.namespace.name": "x-payments-eu"}, Unassigned},
		{"all keys of a matcher must match", map[string]string{"service.name": "checkout-api", "deployment.environment.name": "prod"}, "payments"},
		{"one key of a matcher is not enough", map[string]string{"service.name": "checkout-api", "deployment.environment.name": "dev"}, Unassigned},
		{"first team in file order wins", map[string]string{"service.name": "checkout-api", "deployment.environment.name": "prod", "service.namespace": "infra"}, "payments"},
		{"second matcher of a later team", map[string]string{"service.name": "anything", "deployment.environment.name": "prod"}, "platform"},
		{"star also matches a missing attribute", map[string]string{"deployment.environment.name": "prod"}, "platform"},
		{"nothing matches", map[string]string{"service.name": "lab"}, Unassigned},
		{"no attributes", nil, Unassigned},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := r.Team(tt.attrs); got != tt.want {
				t.Errorf("Team(%v) = %q, want %q", tt.attrs, got, tt.want)
			}
		})
	}
}

func TestNilResolver(t *testing.T) {
	var r *Resolver
	if got := r.Team(map[string]string{"service.name": "x"}); got != Unassigned {
		t.Errorf("nil resolver = %q", got)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct{ name, doc, want string }{
		{"wrong version", "version: 2\n", "version must be 1"},
		{"missing version", "teams: []\n", "version must be 1"},
		{"unknown top-level field", "version: 1\nteam: []\n", "team"},
		{"missing name", "version: 1\nteams:\n  - match:\n      - service.name: a\n", "name is required"},
		{"reserved name", "version: 1\nteams:\n  - name: (unassigned)\n    match:\n      - service.name: a\n", "reserved"},
		{"duplicate team", "version: 1\nteams:\n  - name: a\n    match:\n      - service.name: a\n  - name: a\n    match:\n      - service.name: b\n", "duplicate team"},
		{"no rules", "version: 1\nteams:\n  - name: a\n", "no match rules"},
		{"empty matcher", "version: 1\nteams:\n  - name: a\n    match:\n      - {}\n", "match everything"},
		{"unknown attribute", "version: 1\nteams:\n  - name: a\n    match:\n      - team.label: a\n", "unknown attribute"},
		{"empty pattern", "version: 1\nteams:\n  - name: a\n    match:\n      - service.name: \"\"\n", "empty pattern"},
		{"bad glob", "version: 1\nteams:\n  - name: a\n    match:\n      - service.name: \"[a\"\n", "bad pattern"},
		{"not yaml", "{{{", "parse teams file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.doc))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}
