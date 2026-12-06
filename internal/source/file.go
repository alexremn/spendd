package source

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// ReadFiles reads OTLP JSON files (as written by the Collector file exporter: one export
// request per line; pretty-printed and gzip-compressed files work too) into b. The path
// "-" reads standard input. A file without export requests is counted and skipped; it is
// an error only when no file had any.
func ReadFiles(paths []string, stdin io.Reader, b *Batch) error {
	before := b.Stats.Payloads + b.Stats.LogPayloads
	for _, path := range paths {
		if err := readFile(path, stdin, b); err != nil {
			return err
		}
	}
	switch {
	case b.Stats.Payloads+b.Stats.LogPayloads > before:
		return nil
	case len(paths) == 1:
		return fmt.Errorf("%s: no OTLP export requests found (expected OTLP JSON, one request per line)", paths[0])
	default:
		return fmt.Errorf("no OTLP export requests found in any of %d files (expected OTLP JSON, one request per line)", len(paths))
	}
}

func readFile(path string, stdin io.Reader, b *Batch) error {
	r := stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open telemetry file: %w", err)
		}
		defer f.Close()
		r = f
	}
	before := b.Stats.Payloads + b.Stats.LogPayloads
	if err := Read(r, b); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if b.Stats.Payloads+b.Stats.LogPayloads == before {
		b.Stats.EmptyFiles++
	}
	return nil
}

// errTooLarge stops a request at maxDecodedBytes, the receiver's decoded limit.
var errTooLarge = errors.New("request too large")

// readError is a failure of the underlying reader (file, gzip stream), as opposed to one
// of the decoder's own errors about the JSON.
type readError struct{ err error }

func (e readError) Error() string { return e.err.Error() }
func (e readError) Unwrap() error { return e.err }

// limitedReader lets the decoder read at most limit bytes in total and wraps reader
// errors. Read moves limit forward request by request.
type limitedReader struct {
	r        io.Reader
	n, limit int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n >= l.limit {
		return 0, errTooLarge
	}
	p = p[:min(int64(len(p)), l.limit-l.n)]
	n, err := l.r.Read(p)
	l.n += int64(n)
	if err != nil && err != io.EOF {
		err = readError{err}
	}
	return n, err
}

// Read decodes a stream of OTLP JSON export requests into b. Each request, with the
// whitespace before it, may be at most maxDecodedBytes: the decoder buffers all of it. A
// request cut off by the end of the stream is counted and skipped.
func Read(r io.Reader, b *Batch) error {
	br := bufio.NewReader(r)
	if magic, err := br.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return fmt.Errorf("gzip: %w", err)
		}
		defer zr.Close()
		r = zr
	} else {
		r = br
	}

	lr := &limitedReader{r: r}
	dec := json.NewDecoder(lr)
	for n := 1; ; n++ {
		// The limit only moves forward: what the decoder already buffered stays within it.
		lr.limit = dec.InputOffset() + maxDecodedBytes
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			var syntax *json.SyntaxError
			var read readError
			switch {
			case errors.Is(err, io.EOF):
				return nil
			case errors.Is(err, errTooLarge):
				return fmt.Errorf("request %d: larger than %d MiB", n, maxDecodedBytes>>20)
			case errors.As(err, &read):
				// A failing reader (file, gzip stream): its errors carry no payload bytes.
				return fmt.Errorf("request %d: read: %w", n, read.err)
			case errors.Is(err, io.ErrUnexpectedEOF):
				// The stream ended inside a request: a file still being written, or rotated
				// mid-write. Anything malformed before the end is a syntax error instead.
				b.Stats.TruncatedRequests++
				return nil
			case errors.As(err, &syntax):
				// Position only: the decoder's message quotes the offending character, and
				// payloads can hold prompt text.
				return fmt.Errorf("request %d: invalid JSON at byte %d", n, dec.InputOffset())
			default:
				return fmt.Errorf("request %d: read: %w", n, err)
			}
		}
		if err := b.AddJSON(raw); err != nil {
			return fmt.Errorf("request %d: %w", n, err)
		}
	}
}

// present records that a key exists without keeping, or building a Go value from, what it
// holds. JSON null counts as present.
type present bool

func (p *present) UnmarshalJSON([]byte) error {
	*p = true
	return nil
}

// AddJSON decodes one OTLP JSON export request of any signal into b. Log requests are
// counted and discarded: their syntax is checked, but no value in them is decoded or copied.
func (b *Batch) AddJSON(raw []byte) error {
	var probe struct {
		ResourceSpans   present `json:"resourceSpans"`
		ResourceMetrics present `json:"resourceMetrics"`
		ResourceLogs    present `json:"resourceLogs"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return errors.New("not an OTLP JSON object")
	}
	switch {
	case bool(probe.ResourceSpans):
		return b.AddTracesJSON(raw)
	case bool(probe.ResourceMetrics):
		return b.AddMetricsJSON(raw)
	case bool(probe.ResourceLogs):
		b.Stats.LogPayloads++
	default:
		b.Stats.UnknownPayloads++
	}
	return nil
}

// errMalformed reports an undecodable payload. The decoder's own error is deliberately
// dropped: it can quote bytes of the payload, and payloads may hold prompt content.
func errMalformed(what string) error {
	return fmt.Errorf("malformed OTLP %s request", what)
}

// AddTracesJSON decodes an OTLP/JSON trace export request into b.
func (b *Batch) AddTracesJSON(raw []byte) error {
	td, err := (&ptrace.JSONUnmarshaler{}).UnmarshalTraces(raw)
	if err != nil {
		return errMalformed("JSON traces")
	}
	b.AddTraces(td)
	return nil
}

// AddTracesProto decodes an OTLP/protobuf trace export request into b.
func (b *Batch) AddTracesProto(raw []byte) error {
	td, err := (&ptrace.ProtoUnmarshaler{}).UnmarshalTraces(raw)
	if err != nil {
		return errMalformed("protobuf traces")
	}
	b.AddTraces(td)
	return nil
}

// AddMetricsJSON decodes an OTLP/JSON metric export request into b.
func (b *Batch) AddMetricsJSON(raw []byte) error {
	md, err := (&pmetric.JSONUnmarshaler{}).UnmarshalMetrics(raw)
	if err != nil {
		return errMalformed("JSON metrics")
	}
	b.AddMetrics(md)
	return nil
}

// AddMetricsProto decodes an OTLP/protobuf metric export request into b.
func (b *Batch) AddMetricsProto(raw []byte) error {
	md, err := (&pmetric.ProtoUnmarshaler{}).UnmarshalMetrics(raw)
	if err != nil {
		return errMalformed("protobuf metrics")
	}
	b.AddMetrics(md)
	return nil
}
