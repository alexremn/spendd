package source

import "go.opentelemetry.io/collector/pdata/pmetric"

// AddMetrics extracts token metric data points from md into b.
func (b *Batch) AddMetrics(md pmetric.Metrics) {
	// Implemented in milestone 3.
	_ = md
	b.Stats.Payloads++
}
