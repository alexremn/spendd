package source

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
			if err := ReadFiles([]string{writeTemp(t, tt.data)}, nil, &batch); err != nil {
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
	if err := ReadFiles([]string{"-"}, strings.NewReader(usageRequest("1000000000000002")), &batch); err != nil {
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
	if err := ReadFiles([]string{writeTemp(t, []byte(data))}, nil, &batch); err != nil {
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
		{"truncated gzip", zipped[:len(zipped)-8], "request 3: read: unexpected EOF"},
		{"corrupt gzip header", []byte{0x1f, 0x8b, 'C', 'A'}, "gzip"},
		{"gzip checksum mismatch", badChecksum, "request 3: read: gzip: invalid checksum"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "missing.json")
			if tt.data != nil {
				path = writeTemp(t, tt.data)
			}
			err := ReadFiles([]string{path}, nil, &Batch{})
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
		{"cut-off document followed by another", `{"resourceSpans":[{"k":"` + canary + "\n" + doc, "request 1: invalid JSON at byte 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeTemp(t, []byte(tt.data))
			err := ReadFiles([]string{path}, nil, &Batch{})
			if want := path + ": " + tt.want; err == nil || err.Error() != want {
				t.Errorf("err = %v, want exactly %q", err, want)
			}
		})
	}
}

func TestReadFileDemo(t *testing.T) {
	var batch Batch
	if err := ReadFiles([]string{"../../testdata/demo/traces.jsonl"}, nil, &batch); err != nil {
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

func TestReadFilesSkipsInputsWithoutRequests(t *testing.T) {
	empty := writeTemp(t, nil)
	full := writeTemp(t, []byte(usageRequest("1000000000000002")))
	tests := []struct {
		name  string
		paths []string
		stdin string
	}{
		{"empty file before a full one", []string{empty, full}, ""},
		{"empty file after a full one", []string{full, empty}, ""},
		{"stdin read twice", []string{"-", "-"}, usageRequest("1000000000000002")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var batch Batch
			if err := ReadFiles(tt.paths, strings.NewReader(tt.stdin), &batch); err != nil {
				t.Fatalf("ReadFiles: %v", err)
			}
			if batch.Stats.Payloads != 1 || batch.Stats.EmptyFiles != 1 {
				t.Errorf("stats = %+v, want 1 payload and 1 empty file", batch.Stats)
			}
		})
	}
}

func TestReadFilesFailsWhenNoInputHasRequests(t *testing.T) {
	empty := writeTemp(t, nil)
	tests := []struct {
		name  string
		paths []string
		want  string
	}{
		{"one empty file", []string{empty}, empty + ": no OTLP export requests found (expected OTLP JSON, one request per line)"},
		{"two empty files", []string{empty, empty}, "no OTLP export requests found in any of 2 files (expected OTLP JSON, one request per line)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ReadFiles(tt.paths, nil, &Batch{})
			if err == nil || err.Error() != tt.want {
				t.Errorf("err = %v, want exactly %q", err, tt.want)
			}
		})
	}
}

// A file the Collector is still writing, or one rotated mid-write, ends in a partial line.
func TestReadFilesSkipsCutOffLastRequest(t *testing.T) {
	a := usageRequest("1000000000000002")
	cut := usageRequest("1000000000000003")
	cut = cut[:len(cut)/2]
	tests := []struct {
		name string
		data []byte
	}{
		{"one request per line", []byte(a + "\n" + cut)},
		{"pretty-printed documents", append(indent(t, a), cut...)},
		{"gzip-compressed", gzipped(t, []byte(a+"\n"+cut))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var batch Batch
			if err := ReadFiles([]string{writeTemp(t, tt.data)}, nil, &batch); err != nil {
				t.Fatalf("ReadFiles: %v", err)
			}
			if batch.Stats.Payloads != 1 || batch.Stats.TruncatedRequests != 1 || len(batch.Spans) != 1 {
				t.Errorf("stats = %+v, spans = %d; want 1 payload, 1 truncated request, 1 span", batch.Stats, len(batch.Spans))
			}
		})
	}
}

func TestReadLimitsRequestSize(t *testing.T) {
	// Whitespace counts toward the request it precedes: it is buffered like the request.
	spaces := bytes.Repeat(gzipped(t, bytes.Repeat([]byte(" "), 1<<20)), 4*maxDecodedBytes>>20)
	small := usageRequest("1000000000000002")
	big := `{"resourceSpans":[],"pad":"` + strings.Repeat(canary, 3*maxDecodedBytes/len(canary)) + `"}`
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"whitespace before a request", append(spaces, gzipped(t, []byte("{}"))...), "request 1: larger than 16 MiB"},
		{"oversized second request", []byte(small + "\n" + big), "request 2: larger than 16 MiB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := &countingReader{r: bytes.NewReader(tt.data)}
			err := Read(body, &Batch{})
			if err == nil || err.Error() != tt.want {
				t.Fatalf("err = %v, want exactly %q", err, tt.want)
			}
			if n := body.n.Load(); n > int64(len(tt.data)/2) {
				t.Errorf("read %d of %d bytes: reading did not stop at the limit", n, len(tt.data))
			}
		})
	}
}

func TestReadLimitIsPerRequest(t *testing.T) {
	req := `{"resourceSpans":[],"pad":"` + strings.Repeat("x", maxDecodedBytes/2) + `"}`
	var batch Batch
	if err := Read(strings.NewReader(req+"\n"+req+"\n"+req), &batch); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if batch.Stats.Payloads != 3 {
		t.Errorf("payloads = %d, want 3", batch.Stats.Payloads)
	}
}

func TestAddJSONDoesNotCopyLogs(t *testing.T) {
	const runs = 10
	raw := []byte(`{"resourceLogs":[{"scopeLogs":"` + strings.Repeat(canary, (4<<20)/len(canary)) + `"}]}`)
	var b Batch
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		if err := b.AddJSON(raw); err != nil {
			t.Fatalf("AddJSON: %v", err)
		}
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > uint64(len(raw)) {
		t.Errorf("allocated %d bytes for %d log requests of %d bytes: log values were copied", got, runs, len(raw))
	}
	if b.Stats.LogPayloads != runs {
		t.Errorf("LogPayloads = %d, want %d", b.Stats.LogPayloads, runs)
	}
}
