package source

import (
	"context"
	"errors"
	"io"
)

// Receive listens for OTLP/HTTP on addr until ctx is done and extracts what it receives
// into b. Progress and warnings go to log.
func Receive(ctx context.Context, addr string, b *Batch, log io.Writer) error {
	// Implemented in milestone 5.
	_, _, _, _ = ctx, addr, b, log
	return errors.New("otlp-http: not implemented yet")
}
