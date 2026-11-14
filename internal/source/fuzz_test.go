package source

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

// seedLines adds every line of an OTLP JSON fixture as a fuzz seed.
func seedLines(f *testing.F, path string) {
	f.Helper()
	file, err := os.Open(path)
	if err != nil {
		f.Fatal(err)
	}
	defer file.Close()
	sc := bufio.NewScanner(file)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		f.Add(sc.Bytes())
	}
	if err := sc.Err(); err != nil {
		f.Fatal(err)
	}
}

// checkBatch asserts what every extracted batch must satisfy, whatever the input was.
func checkBatch(t *testing.T, b *Batch) {
	t.Helper()
	for _, s := range b.Spans {
		tk := s.Tokens
		if !tk.Any() || tk.Input < 0 || tk.Output < 0 || tk.CacheRead < 0 || tk.CacheWrite < 0 || tk.Reasoning < 0 {
			t.Fatalf("span with unusable tokens extracted: %+v", tk)
		}
		if s.End.IsZero() {
			t.Fatal("span without a timestamp extracted")
		}
	}
	for _, p := range b.Points {
		if !(p.Value >= 0) || p.Time.IsZero() || p.Family == 0 || p.Kind == 0 {
			t.Fatalf("unusable metric point extracted: value=%v time=%v family=%d kind=%d", p.Value, p.Time, p.Family, p.Kind)
		}
	}
}

// FuzzAddJSON: arbitrary bytes never panic, never yield unusable records, and an error
// never echoes the input (payloads can hold prompt content).
func FuzzAddJSON(f *testing.F) {
	seedLines(f, "../../testdata/demo/traces.jsonl")
	seedLines(f, "../../testdata/demo/metrics.jsonl")
	f.Add([]byte(`{"resourceLogs":[]}`))
	f.Add([]byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"zz"}]}]}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		const marker = "FUZZ-CONTENT-MARKER"
		b := &Batch{}
		err := b.AddJSON(append([]byte(nil), data...))
		if err != nil && strings.Contains(string(data), marker) && strings.Contains(err.Error(), marker) {
			t.Fatalf("error echoes the payload: %v", err)
		}
		checkBatch(t, b)
	})
}

// FuzzAddProto: arbitrary bytes fed to the protobuf decoders never panic.
func FuzzAddProto(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0x0a, 0x00})
	f.Add([]byte{0x0a, 0x04, 0x12, 0x02, 0x12, 0x00})
	f.Fuzz(func(t *testing.T, data []byte) {
		b := &Batch{}
		_ = b.AddTracesProto(data)
		_ = b.AddMetricsProto(data)
		checkBatch(t, b)
	})
}
