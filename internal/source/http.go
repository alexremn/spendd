package source

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	maxWireBytes    = 16 << 20  // request body as sent, possibly compressed
	maxDecodedBytes = 64 << 20  // request body after decompression
	maxRecords      = 5_000_000 // links + spans + points held in memory
	shutdownTimeout = 5 * time.Second

	pathTraces  = "/v1/traces"
	pathMetrics = "/v1/metrics"
	pathLogs    = "/v1/logs"
)

// Receive listens for OTLP/HTTP on addr until ctx is done and extracts what it receives
// into b. Progress and warnings go to log.
func Receive(ctx context.Context, addr string, b *Batch, log io.Writer) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("otlp-http: %w", err)
	}
	return serve(ctx, ln, b, log)
}

// serve is a bounded capture on ln: it returns once ctx is done, with everything
// received merged into b.
func serve(ctx context.Context, ln net.Listener, b *Batch, log io.Writer) error {
	rc := &receiver{log: log}
	srv := &http.Server{
		Handler:           rc.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	fmt.Fprintf(log, "otlp-http: receiving on http://%s (POST %s, %s, %s)\n", ln.Addr(), pathTraces, pathMetrics, pathLogs)
	if !isLoopback(ln.Addr()) {
		fmt.Fprintf(log, "otlp-http: WARNING: %s is not a loopback address; the receiver is unauthenticated and plaintext, bind it only to loopback or a trusted network\n", ln.Addr())
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	var err error
	select {
	case <-ctx.Done():
		shutdown(srv)
		err = <-errc
	case err = <-errc:
		shutdown(srv)
	}

	s := rc.closeInto(b)
	fmt.Fprintf(log, "otlp-http: stopped; accepted %d requests (%d spans, %d token metric points), discarded %d log payloads\n",
		s.Payloads+s.LogPayloads, s.SpansSeen, s.PointsSeen, s.LogPayloads)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return fmt.Errorf("otlp-http: serve: %w", err)
}

// shutdown lets in-flight requests finish, but a slow client must not hold the capture open.
func shutdown(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if srv.Shutdown(ctx) != nil {
		srv.Close()
	}
}

// isLoopback reports whether addr only accepts connections from this host.
func isLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

// receiver collects what concurrent handlers decode. Batch is not safe for concurrent
// use, so every request decodes into its own Batch and merges it here under mu.
type receiver struct {
	log    io.Writer
	mu     sync.Mutex
	batch  Batch
	closed bool // the batch was handed to serve's caller; later data is dropped
	full   bool // maxRecords reached and logged
}

type decodeFunc func(*Batch, []byte) error

func (rc *receiver) routes() http.Handler {
	// Method patterns make ServeMux answer 404 and 405 (with Allow) itself.
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+pathTraces, rc.export((*Batch).AddTracesProto, (*Batch).AddTracesJSON))
	mux.HandleFunc("POST "+pathMetrics, rc.export((*Batch).AddMetricsProto, (*Batch).AddMetricsJSON))
	mux.HandleFunc("POST "+pathLogs, rc.discardLogs)
	return mux
}

func (rc *receiver) export(proto, json decodeFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mediaType, ok := encodingOf(r)
		if !ok {
			fail(w, http.StatusUnsupportedMediaType)
			return
		}
		body, status := readBody(w, r)
		if status != http.StatusOK {
			fail(w, status)
			return
		}
		decode := proto
		if mediaType == "application/json" {
			decode = json
		}
		var local Batch
		if decode(&local, body) != nil {
			// Never the decoder's error: it can quote payload bytes.
			http.Error(w, "malformed OTLP request", http.StatusBadRequest)
			return
		}
		rc.accept(w, mediaType, &local)
	}
}

// discardLogs counts a log export request without decompressing or decoding it: log
// records carry prompt and completion content.
func (rc *receiver) discardLogs(w http.ResponseWriter, r *http.Request) {
	mediaType, ok := encodingOf(r)
	if !ok {
		fail(w, http.StatusUnsupportedMediaType)
		return
	}
	if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxWireBytes)); err != nil {
		fail(w, statusOf(err))
		return
	}
	rc.accept(w, mediaType, &Batch{Stats: Stats{LogPayloads: 1}})
}

// encodingOf returns the request's OTLP media type and whether it is supported.
func encodingOf(r *http.Request) (string, bool) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return "", false
	}
	return mediaType, mediaType == "application/x-protobuf" || mediaType == "application/json"
}

// readBody reads the request body within the wire and decompressed size limits.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, int) {
	var body io.Reader = http.MaxBytesReader(w, r.Body, maxWireBytes)
	switch r.Header.Get("Content-Encoding") {
	case "", "identity":
	case "gzip":
		zr, err := gzip.NewReader(body)
		if err != nil {
			return nil, statusOf(err)
		}
		defer zr.Close()
		body = zr
	default:
		return nil, http.StatusUnsupportedMediaType
	}
	// One byte past the limit tells "exactly at the limit" from "over it" without
	// inflating more of a compression bomb.
	data, err := io.ReadAll(io.LimitReader(body, maxDecodedBytes+1))
	if err != nil {
		return nil, statusOf(err)
	}
	if len(data) > maxDecodedBytes {
		return nil, http.StatusRequestEntityTooLarge
	}
	return data, http.StatusOK
}

func statusOf(err error) int {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

func fail(w http.ResponseWriter, status int) {
	http.Error(w, http.StatusText(status), status)
}

// accept merges a request's batch and answers with an empty export response: zero bytes
// in protobuf, {} in JSON.
func (rc *receiver) accept(w http.ResponseWriter, mediaType string, local *Batch) {
	if !rc.add(local) {
		fail(w, http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.WriteHeader(http.StatusOK)
	if mediaType == "application/json" {
		w.Write([]byte("{}"))
	}
}

// add merges local into the capture. It reports false when the capture is full or closed.
func (rc *receiver) add(local *Batch) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.closed {
		return false
	}
	if len(rc.batch.Links)+len(rc.batch.Spans)+len(rc.batch.Points) >= maxRecords {
		if !rc.full {
			rc.full = true
			fmt.Fprintf(rc.log, "otlp-http: capture full (%d records); rejecting further requests with 503\n", maxRecords)
		}
		return false
	}
	rc.batch.merge(local)
	return true
}

// closeInto ends the capture, merges it into b and returns its statistics. Handlers that
// finish later drop their data instead of touching b.
func (rc *receiver) closeInto(b *Batch) Stats {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.closed = true
	b.merge(&rc.batch)
	return rc.batch.Stats
}

// merge appends everything in o to b.
func (b *Batch) merge(o *Batch) {
	b.Links = append(b.Links, o.Links...)
	b.Spans = append(b.Spans, o.Spans...)
	b.Points = append(b.Points, o.Points...)
	b.Stats.Payloads += o.Stats.Payloads
	b.Stats.SpansSeen += o.Stats.SpansSeen
	b.Stats.PointsSeen += o.Stats.PointsSeen
	b.Stats.InvalidSpans += o.Stats.InvalidSpans
	b.Stats.InvalidPoints += o.Stats.InvalidPoints
	b.Stats.LogPayloads += o.Stats.LogPayloads
	b.Stats.UnknownPayloads += o.Stats.UnknownPayloads
}
