package cli

import (
	"errors"
	"io"
)

func runReconcile(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	// Implemented in milestone 6.
	_, _, _, _ = args, stdin, stdout, stderr
	return errors.New("reconcile: not implemented yet")
}
