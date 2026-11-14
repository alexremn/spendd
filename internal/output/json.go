package output

import (
	"errors"
	"io"

	"github.com/alexremn/spendd/internal/analyze"
)

// JSON writes the analysis as versioned, deterministic JSON at full granularity.
func JSON(w io.Writer, r *analyze.Result) error {
	// Implemented in milestone 4.
	_, _ = w, r
	return errors.New("json output: not implemented yet")
}
