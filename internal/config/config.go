// Package config loads the user-provided files: teams.yaml and price overrides.
package config

import (
	"fmt"
	"io"
	"os"

	"github.com/alexremn/spendd/internal/attribution"
	"github.com/alexremn/spendd/internal/pricing"
)

// maxFileBytes bounds configuration files; they are small by nature.
const maxFileBytes = 8 << 20

// Teams loads teams.yaml. An empty path means no team mapping.
func Teams(path string) (*attribution.Resolver, error) {
	if path == "" {
		return nil, nil
	}
	data, err := read(path)
	if err != nil {
		return nil, err
	}
	r, err := attribution.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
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
		return nil, fmt.Errorf("%s: %w", path, err)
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
