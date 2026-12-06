package strictyaml

import (
	"errors"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type doc struct {
	Name  string   `yaml:"name"`
	Items []string `yaml:"items"`
	Count *int     `yaml:"count"`
	Ratio float64  `yaml:"ratio"`
	On    bool     `yaml:"on"`
	Bad   refusing `yaml:"bad"`
}

// refusing is a field type that refuses every value, as a strict scalar
// type of a caller does.
type refusing struct{}

func (*refusing) UnmarshalYAML(*yaml.Node) error { return errors.New("refused by the field") }

func TestDecode_AcceptsOneKnownDocument(t *testing.T) {
	var got doc

	err := Decode([]byte("# leading comment\nname: a\nitems: [x, y]\n"), &got)

	if err != nil || got.Name != "a" || len(got.Items) != 2 {
		t.Errorf("Decode() = %+v, %v", got, err)
	}
}

func TestDecode_Refuses(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{"empty input", "", []string{"empty document"}},
		{"comments only", "# nothing\n", []string{"empty document"}},
		{"unknown key", "name: a\ntitle: b\n", []string{`line 2: unknown key "title"`}},
		{"a scalar for a list", "items: x\n", []string{"line 1: `x` is not a list"}},
		{"a list for a text", "name: [a]\n", []string{"line 1: a list is not text"}},
		{"a mapping for a text", "name: {a: b}\nitems: [x]\n", []string{"line 1: a mapping is not text"}},
		{"a scalar for a mapping", "- a\n", []string{"line 1: a list is not a mapping"}},
		{"text for a count", "count: many\n", []string{"line 1: `many` is not a whole number"}},
		{"text for a ratio", "ratio: half\n", []string{"line 1: `half` is not a number"}},
		{"text for a flag", "on: maybe\n", []string{"line 1: `maybe` is not true or false"}},
		{"an error of a field type", "bad: x\n", []string{"refused by the field"}},
		{"two errors", "title: a\nitems: x\n", []string{`line 1: unknown key "title"` + "\n" + "line 2: `x` is not a list"}},
		{"alias", "name: &n a\nitems: [*n]\n", []string{"line 2", "aliases"}},
		{"merge key", "base: &b {name: a}\n<<: *b\n", []string{"aliases"}},
		{"second document", "name: a\n---\nname: b\n", []string{"multiple YAML documents"}},
		{"malformed second document", "name: a\n---\nname: [\n", []string{"after the first document"}},
		{"syntax error", "name: [\n", []string{"yaml"}},
		{"wrong type", "items: x\n", []string{"line 1"}},
		{"duplicate key", "name: a\nname: b\n", []string{"already"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got doc

			err := Decode([]byte(tt.src), &got)

			if err == nil {
				t.Fatalf("Decode() = %+v, want an error containing %q", got, tt.want)
			}
			if strings.Contains(err.Error(), "strictyaml.") || strings.Contains(err.Error(), "unmarshal") {
				t.Errorf("error %q is in the YAML library's words", err)
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
		})
	}
}
