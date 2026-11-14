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

// ReadFile reads an OTLP JSON file (as written by the Collector file exporter: one export
// request per line; pretty-printed and gzip-compressed files work too) into b.
// The path "-" reads standard input.
func ReadFile(path string, stdin io.Reader, b *Batch) error {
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
		return fmt.Errorf("%s: no OTLP export requests found (expected OTLP JSON, one request per line)", path)
	}
	return nil
}

// Read decodes a stream of OTLP JSON export requests into b.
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

	dec := json.NewDecoder(r)
	for n := 1; ; n++ {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			var syntax *json.SyntaxError
			switch {
			case errors.Is(err, io.EOF):
				return nil
			case errors.As(err, &syntax), errors.Is(err, io.ErrUnexpectedEOF):
				// Position only: the decoder's message quotes the offending character, and
				// payloads can hold prompt text.
				return fmt.Errorf("request %d: invalid JSON at byte %d", n, dec.InputOffset())
			default:
				// A failing reader (file, gzip stream): its errors carry no payload bytes.
				return fmt.Errorf("request %d: read: %w", n, err)
			}
		}
		if err := b.AddJSON(raw); err != nil {
			return fmt.Errorf("request %d: %w", n, err)
		}
	}
}

// AddJSON decodes one OTLP JSON export request of any signal into b. Log requests are
// counted and discarded without being decoded.
func (b *Batch) AddJSON(raw []byte) error {
	var probe struct {
		ResourceSpans   json.RawMessage `json:"resourceSpans"`
		ResourceMetrics json.RawMessage `json:"resourceMetrics"`
		ResourceLogs    json.RawMessage `json:"resourceLogs"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return errors.New("not an OTLP JSON object")
	}
	switch {
	case probe.ResourceSpans != nil:
		return b.AddTracesJSON(raw)
	case probe.ResourceMetrics != nil:
		return b.AddMetricsJSON(raw)
	case probe.ResourceLogs != nil:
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
