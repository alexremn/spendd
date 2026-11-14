package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestRunCleansErrors: an error can embed an attacker-chosen string (here a file name with
// a terminal title escape); it must reach stderr with its control characters replaced.
func TestRunCleansErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "\x1b]0;x\x07.jsonl")
	code, _, stderr := runSpendd(t, "", "analyze", path)
	if code != exitError {
		t.Errorf("exit %d, want %d", code, exitError)
	}
	for _, c := range stderr {
		if c != '\n' && (c < 0x20 || c == 0x7f) {
			t.Fatalf("control character %q reached stderr: %q", c, stderr)
		}
	}
	if !strings.Contains(stderr, "�]0;x�.jsonl") {
		t.Errorf("stderr lacks the cleaned file name: %q", stderr)
	}
}
