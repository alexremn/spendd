package cli

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden files")

// golden compares got with testdata/golden/<name>, or rewrites that file under -update
// (make golden-update).
func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create golden directory: %v", err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatalf("write golden file: %v", err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden file (make golden-update creates it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s: output differs from the golden file; if the change is intended, run make golden-update and review the diff\n%s",
			path, firstDiff(want, got))
	}
}

// firstDiff describes the first line where two different outputs part ways.
func firstDiff(want, got []byte) string {
	w, g := strings.Split(string(want), "\n"), strings.Split(string(got), "\n")
	for i := 0; ; i++ {
		switch {
		case i >= len(w) || i >= len(g):
			return fmt.Sprintf("line %d: want %d lines, got %d", i+1, len(w), len(g))
		case w[i] != g[i]:
			return fmt.Sprintf("first difference at line %d:\nwant: %q\n got: %q", i+1, w[i], g[i])
		}
	}
}

func TestFirstDiff(t *testing.T) {
	tests := []struct {
		name, want, got, wantMsg string
	}{
		{"changed line", "a\nb\nc\n", "a\nB\nc\n", "first difference at line 2:\nwant: \"b\"\n got: \"B\""},
		{"extra line", "a\n", "a\nb\n", "first difference at line 2:\nwant: \"\"\n got: \"b\""},
		{"missing trailing newline", "a\n", "a", "line 2: want 2 lines, got 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := firstDiff([]byte(tt.want), []byte(tt.got)); got != tt.wantMsg {
				t.Errorf("firstDiff = %q, want %q", got, tt.wantMsg)
			}
		})
	}
}
