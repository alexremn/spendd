// Package config loads the user-provided files: teams.yaml and price overrides.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/alexremn/spendd/internal/attribution"
	"github.com/alexremn/spendd/internal/pricing"
)

// maxFileBytes bounds configuration files; they are small by nature.
const maxFileBytes = 8 << 20

// Teams loads teams.yaml. An empty path means no team mapping.
func Teams(path string) (*attribution.Rules, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config file: %w", err)
	}
	defer f.Close()
	// Load applies its own, smaller size limit.
	r, err := attribution.Load(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, plain(err))
	}
	return r, nil
}

// Prices returns the embedded price table with the table at path, if any, layered on top.
func Prices(path string) (*pricing.Table, error) {
	table, err := pricing.Default()
	if err != nil {
		return nil, err
	}
	if path == "" {
		return table, nil
	}
	data, err := read(path)
	if err != nil {
		return nil, err
	}
	over, err := pricing.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, plain(err))
	}
	return table.Merge(over), nil
}

func read(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, maxFileBytes)
	}
	return data, nil
}

// What the decoders quote from a file, replaced by "…" so that errors carry only fixed text
// and line numbers. Backticks enclose a raw value, possibly over several lines and holding
// backticks and those very words itself, so the match runs to the last of them: a message
// listing several errors keeps only its first line number. Double quotes enclose an escaped
// string. Single quotes enclose an anchor name, also of one character after "anchor";
// elsewhere a single character between them is the YAML parser's own ("expected ':'").
var (
	backticked   = regexp.MustCompile("`(?s:.*)`( is not | into | as a )")
	doubleQuoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	singleQuoted = regexp.MustCompile(`(anchor )'[^'\n]*'|()'[^'\n]{2,}'`)
	// The YAML library's message that names the Go type a value is decoded into.
	wrongKind = regexp.MustCompile("cannot (?:unmarshal|decode) (!!\\w+)(?: `…`)? (?:into|as a) \\S+")
)

// plain returns err's message without anything the file wrote or a Go type name.
func plain(err error) error {
	msg := backticked.ReplaceAllString(err.Error(), "`…`$1")
	msg = doubleQuoted.ReplaceAllString(msg, `"…"`)
	msg = singleQuoted.ReplaceAllString(msg, "$1$2'…'")
	msg = wrongKind.ReplaceAllString(msg, "unexpected $1 value")
	return errors.New(msg)
}
