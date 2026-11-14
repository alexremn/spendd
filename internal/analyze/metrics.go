package analyze

import "github.com/alexremn/spendd/internal/source"

// metricUsage converts token metric points into reported totals per
// (resource, provider, model, UTC day). Points of resources for which skip returns true
// are not counted. See "Counting tokens once / Metrics" in ARCHITECTURE.md.
func metricUsage(points []source.Point, skip func(source.Resource) bool, c *Counting, warn *warnings, res *Result) ([]usage, error) {
	// Implemented in milestone 3.
	_ = points
	_ = skip
	_ = c
	_ = warn
	_ = res
	return nil, nil
}
