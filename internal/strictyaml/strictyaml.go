// Package strictyaml decodes the YAML files a user writes so that a typo or
// a trick cannot silently switch a setting off or multiply the work of
// reading them.
package strictyaml

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Decode decodes the one YAML document in data into v. It refuses YAML
// aliases, keys v has no field for, an empty document and a second document.
func Decode(data []byte, v any) error {
	if err := rejectAliases(data); err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		var typeErr *yaml.TypeError
		switch {
		case errors.Is(err, io.EOF):
			return errors.New("empty document")
		case errors.As(err, &typeErr):
			return plainErrors(typeErr.Errors)
		}
		return err
	}
	var next yaml.Node
	switch err := dec.Decode(&next); {
	case err == nil:
		return errors.New("multiple YAML documents, want one")
	case !errors.Is(err, io.EOF):
		return fmt.Errorf("after the first document: %w", err)
	}
	return nil
}

// Int is an integer that must be written as one: the YAML library decodes
// 1.9 into a Go int as 1, so a version field of int would accept it.
type Int int

// UnmarshalYAML accepts a scalar the YAML library resolves as an integer.
func (n *Int) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!int" {
		return fmt.Errorf("line %d: %s is not an integer", node.Line, found(node.ShortTag(), node.Value))
	}
	var v int
	if err := node.Decode(&v); err != nil {
		return err
	}
	*n = Int(v)
	return nil
}

// The messages of the YAML library that name the Go types a file decodes
// into, which mean nothing to the person who wrote the file.
var (
	unknownField   = regexp.MustCompile(`^(line \d+): field (.*) not found in type .*$`)
	cannotDecodeAs = regexp.MustCompile("^(line \\d+): cannot unmarshal (!![a-z]+)(?: `(.*)`)? into (.*)$")
)

// plainErrors rewrites the library's decoding errors, one per line, in the
// terms of the file.
func plainErrors(lines []string) error {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if m := unknownField.FindStringSubmatch(line); m != nil {
			line = fmt.Sprintf("%s: unknown key %q", m[1], m[2])
		} else if m := cannotDecodeAs.FindStringSubmatch(line); m != nil {
			line = fmt.Sprintf("%s: %s is not %s", m[1], found(m[2], m[3]), wanted(m[4]))
		}
		out = append(out, line)
	}
	return errors.New(strings.Join(out, "\n"))
}

// found names what the file has where something else was wanted.
func found(tag, value string) string {
	switch tag {
	case "!!map":
		return "a mapping"
	case "!!seq":
		return "a list"
	}
	return "`" + value + "`"
}

// wanted names what a Go type wants, as the file would write it.
func wanted(goType string) string {
	goType = strings.TrimLeft(goType, "*")
	switch {
	case strings.HasPrefix(goType, "[]"):
		return "a list"
	case goType == "string":
		return "text"
	case goType == "bool":
		return "true or false"
	case strings.HasPrefix(goType, "int"), strings.HasPrefix(goType, "uint"):
		return "a whole number"
	case strings.HasPrefix(goType, "float"):
		return "a number"
	}
	return "a mapping"
}

// rejectAliases refuses YAML aliases: every alias is decoded again where it
// is used, so a small file could expand into a large one.
func rejectAliases(data []byte) error {
	var tree yaml.Node
	if err := yaml.Unmarshal(data, &tree); err != nil {
		return err
	}
	if a := findAlias(&tree); a != nil {
		return fmt.Errorf("line %d: YAML aliases are not supported", a.Line)
	}
	return nil
}

// findAlias returns the first alias node under n, or nil. It recurses at
// most as deep as the YAML parser's own depth limit.
func findAlias(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode {
		return n
	}
	for _, c := range n.Content {
		if a := findAlias(c); a != nil {
			return a
		}
	}
	return nil
}
