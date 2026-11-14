package source

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "telemetry.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// usageRequest is a trace export request with one usage span; the span carries content.
func usageRequest(id string) string {
	return tracesRequest([]string{kv("service.name", sv("svc"))}, spanJSON(
		`"spanId":"`+id+`","endTimeUnixNano":"`+endNanos+`"`,
		kv("gen_ai.usage.input_tokens", iv(10)),
		kv("gen_ai.input.messages", sv(canary)),
	))
}

func indent(t *testing.T, docs ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	for _, d := range docs {
		if err := json.Indent(&buf, []byte(d), "", "  "); err != nil {
			t.Fatal(err)
		}
		buf.WriteString("\n")
	}
	return buf.Bytes()
}

func TestReadFileFormats(t *testing.T) {
	a, b := usageRequest("1000000000000002"), usageRequest("1000000000000003")
	jsonl := a + "\n" + b + "\n"
	tests := []struct {
		name string
		data []byte
	}{
		{"one request per line", []byte(jsonl)},
		{"no trailing newline", []byte(a + "\n" + b)},
		{"pretty-printed documents", indent(t, a, b)},
		{"gzip-compressed", gzipped(t, []byte(jsonl))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var batch Batch
			if err := ReadFile(writeTemp(t, tt.data), nil, &batch); err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if batch.Stats.Payloads != 2 || len(batch.Spans) != 2 {
				t.Errorf("payloads = %d, spans = %d, want 2, 2", batch.Stats.Payloads, len(batch.Spans))
			}
		})
	}
}

func TestReadFileStdin(t *testing.T) {
	var batch Batch
	if err := ReadFile("-", strings.NewReader(usageRequest("1000000000000002")), &batch); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if batch.Stats.Payloads != 1 || len(batch.Spans) != 1 {
		t.Errorf("payloads = %d, spans = %d, want 1, 1", batch.Stats.Payloads, len(batch.Spans))
	}
}

func TestReadFileMixedSignals(t *testing.T) {
	// Not valid OTLP: decoding it would fail, so success shows logs are never decoded.
	logs := `{"resourceLogs":[{"scopeLogs":"` + canary + `"}]}`
	data := strings.Join([]string{
		usageRequest("1000000000000002"),
		string(metricsJSONBody(t)),
		logs,
		`{"hello":"` + canary + `"}`,
	}, "\n")

	var batch Batch
	if err := ReadFile(writeTemp(t, []byte(data)), nil, &batch); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	s := batch.Stats
	if s.Payloads != 2 || s.LogPayloads != 1 || s.UnknownPayloads != 1 || len(batch.Spans) != 1 {
		t.Errorf("stats = %+v, spans = %d; want 2 payloads, 1 log, 1 unknown, 1 span", s, len(batch.Spans))
	}
	if strings.Contains(fmt.Sprintf("%+v", batch), canary) {
		t.Errorf("content reached the batch: %+v", batch)
	}
}

func TestReadFileErrors(t *testing.T) {
	jsonl := usageRequest("1000000000000002") + "\n" + usageRequest("1000000000000003") + "\n"
	zipped := gzipped(t, []byte(jsonl))
	badChecksum := bytes.Clone(zipped)
	badChecksum[len(badChecksum)-8] ^= 0xff // CRC-32 in the gzip trailer
	tests := []struct {
		name    string
		data    []byte // nil: the file does not exist
		wantErr string
	}{
		{"missing file", nil, "open telemetry file"},
		{"empty file", []byte{}, "no OTLP export requests found"},
		{"only unrelated JSON objects", []byte(`{"hello":"` + canary + `"}` + "\n" + `{"a":1}`), "no OTLP export requests found"},
		{"malformed JSON", []byte(usageRequest("1000000000000002") + "\n" + `{"resourceSpans":[` + canary + `]}`), "request 2: invalid JSON"},
		{"top-level JSON string", []byte(`"` + canary + `"`), "request 1: not an OTLP JSON object"},
		{"wrongly typed traces field", []byte(`{"resourceSpans":"` + canary + `"}`), "request 1: malformed OTLP JSON traces request"},
		{"invalid trace ID", []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` + canary + `"}]}]}]}`), "request 1: malformed OTLP JSON traces request"},
		{"wrongly typed metrics field", []byte(`{"resourceMetrics":[{"scopeMetrics":"` + canary + `"}]}`), "request 1: malformed OTLP JSON metrics request"},
		{"truncated gzip", zipped[:len(zipped)-8], "invalid JSON"},
		{"corrupt gzip header", []byte{0x1f, 0x8b, 'C', 'A'}, "gzip"},
		{"gzip checksum mismatch", badChecksum, "request 3: read: gzip: invalid checksum"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "missing.json")
			if tt.data != nil {
				path = writeTemp(t, tt.data)
			}
			err := ReadFile(path, nil, &Batch{})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), canary) {
				t.Errorf("payload leaked into the error: %v", err)
			}
		})
	}
}

// TestReadFileInvalidJSONNamesOnlyPosition: encoding/json quotes the offending character,
// which here is a rune of the canary. The error must be exactly the fixed message.
func TestReadFileInvalidJSONNamesOnlyPosition(t *testing.T) {
	doc := usageRequest("1000000000000002")
	tests := []struct {
		name, data, want string
	}{
		{"file starts with content", canary + "\n" + doc, "request 1: invalid JSON at byte 0"},
		{"trailing junk after a valid document", doc + "\n" + canary, fmt.Sprintf("request 2: invalid JSON at byte %d", len(doc))},
		{"junk inside a literal", doc + "\ntru" + canary, fmt.Sprintf("request 2: invalid JSON at byte %d", len(doc))},
		{"truncated document", `{"resourceSpans":[{"k":"` + canary, "request 1: invalid JSON at byte 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeTemp(t, []byte(tt.data))
			err := ReadFile(path, nil, &Batch{})
			if want := path + ": " + tt.want; err == nil || err.Error() != want {
				t.Errorf("err = %v, want exactly %q", err, want)
			}
		})
	}
}

func TestReadFileDemo(t *testing.T) {
	var batch Batch
	if err := ReadFile("../../testdata/demo/traces.jsonl", nil, &batch); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	// testdata/demo/traces.jq: 6 requests (the first is re-delivered), 19 spans, 11 of
	// them with usage. De-duplication is analyze's job, so the re-delivered pair counts twice.
	want := Stats{Payloads: 6, SpansSeen: 19}
	if batch.Stats != want || len(batch.Spans) != 11 || len(batch.Links) != 19 {
		t.Errorf("stats = %+v, %d spans, %d links; want %+v, 11 spans, 19 links", batch.Stats, len(batch.Spans), len(batch.Links), want)
	}
	deprecated := 0
	for _, s := range batch.Spans {
		if s.Deprecated {
			deprecated++
		}
	}
	if deprecated != 1 {
		t.Errorf("%d spans use deprecated names, want 1 (search-ranker)", deprecated)
	}
	if strings.Contains(fmt.Sprintf("%+v", batch), canary) {
		t.Error("demo content canary reached the batch")
	}
}
