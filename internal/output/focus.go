package output

import (
	"errors"
	"io"

	"github.com/alexremn/spendd/internal/analyze"
)

// FocusVersion is the FOCUS specification version the CSV columns are taken from.
const FocusVersion = "1.4"

// FocusCSV writes the analysis as FOCUS-style CSV.
func FocusCSV(w io.Writer, r *analyze.Result) error {
	// Implemented in milestone 4.
	_, _ = w, r
	return errors.New("focus-csv output: not implemented yet")
}
