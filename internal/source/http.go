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
	"strings"
	"sync"
	"time"
)

// Body limits. They cannot be much lower: instrumentations that capture content put whole
// prompts and completions into span attributes, and exporters send hundreds of spans per
// request. They still allow a lot: degenerate input (empty or deeply nested messages) can
// cost roughly 100x its decoded size in memory, about 1.6 GiB per request, with
// maxInFlight requests decoding at once.
const (
	maxWireBytes    = 4 << 20  // request body as sent, possibly compressed
	maxDecodedBytes = 16 << 20 // request body after decompression
)

const (
	maxInFlight     = 2         // requests reading or decoding a body at once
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
	rc := newReceiver(log)
	loopback := isLoopback(ln.Addr())
	srv := &http.Server{
		Handler:           rc.routes(loopback),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	fmt.Fprintf(log, "otlp-http: receiving on http://%s (POST %s, %s, %s)\n", ln.Addr(), pathTraces, pathMetrics, pathLogs)
	if !loopback {
		fmt.Fprintf(log, "otlp-http: WARNING: %s is not a loopback address. The receiver is unauthenticated and plaintext: "+
			"any peer that can reach it can add fake usage to the result or exhaust this process's memory. "+
			"Bind it only to loopback or a trusted network.\n", ln.Addr())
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

	logSummary(log, rc.closeInto(b))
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

func logSummary(log io.Writer, s Stats) {
	line := fmt.Sprintf("otlp-http: stopped; accepted %d requests (%d spans, %d token metric points), discarded %d log payloads",
		s.Payloads+s.LogPayloads, s.SpansSeen, s.PointsSeen, s.LogPayloads)
	if s.RejectedRequests > 0 {
		line += fmt.Sprintf("; REJECTED %d requests (capture full or body too large): the result is incomplete", s.RejectedRequests)
	}
	fmt.Fprintln(log, line)
}

// isLoopback reports whether addr only accepts connections from this host.
func isLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

// loopbackHost reports whether a Host header (port optional) names this machine.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// receiver collects what concurrent handlers decode. Batch is not safe for concurrent
// use, so every request decodes into its own Batch and merges it here under mu.
type receiver struct {
	log   io.Writer
	slots chan struct{} // semaphore of maxInFlight: decoding is what costs memory

	mu     sync.Mutex
	batch  Batch
	closed bool // the batch was handed to serve's caller; later data is dropped
	full   bool // maxRecords reached and logged
}

func newReceiver(log io.Writer) *receiver {
	return &receiver{log: log, slots: make(chan struct{}, maxInFlight)}
}

type decodeFunc func(*Batch, []byte) error

// routes serves the OTLP endpoints. checkHost (for loopback listeners) refuses requests
// for any other host name: through DNS rebinding a web page can make the browser post to
// a loopback port under the attacker's name.
func (rc *receiver) routes(checkHost bool) http.Handler {
	// Method patterns make ServeMux answer 404 and 405 (with Allow) itself.
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+pathTraces, rc.export((*Batch).AddTracesProto, (*Batch).AddTracesJSON))
	mux.HandleFunc("POST "+pathMetrics, rc.export((*Batch).AddMetricsProto, (*Batch).AddMetricsJSON))
	mux.HandleFunc("POST "+pathLogs, rc.discardLogs)
	if !checkHost {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (rc *receiver) export(proto, json decodeFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mediaType, ok := encodingOf(r)
		if !ok {
			fail(w, http.StatusUnsupportedMediaType)
			return
		}
		// Wait for a slot rather than refuse: an exporter answered 503 may drop the batch,
		// and a short capture would never see it again.
		select {
		case rc.slots <- struct{}{}:
			defer func() { <-rc.slots }()
		case <-r.Context().Done():
			return
		}
		body, status := readBody(w, r)
		if status != http.StatusOK {
			if status == http.StatusRequestEntityTooLarge {
				rc.reject()
			}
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
// records carry prompt and completion content. Draining needs no slot, and a refused log
// request is not counted as rejected: logs never hold usage spendd counts.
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

// add merges local into the capture. It reports false when the capture is closed, or full
// and local holds records; log payloads and empty requests cost no memory and are taken.
func (rc *receiver) add(local *Batch) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.closed {
		return false
	}
	held := len(rc.batch.Links) + len(rc.batch.Spans) + len(rc.batch.Points)
	if held >= maxRecords && len(local.Links)+len(local.Spans)+len(local.Points) > 0 {
		rc.batch.Stats.RejectedRequests++
		if !rc.full {
			rc.full = true
			fmt.Fprintf(rc.log, "otlp-http: capture full (%d records); rejecting further requests with 503\n", maxRecords)
		}
		return false
	}
	rc.batch.merge(local)
	return true
}

// reject counts a request refused although it may have held usage, so the analysis can
// say its result is incomplete.
func (rc *receiver) reject() {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if !rc.closed {
		rc.batch.Stats.RejectedRequests++
	}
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
	b.Stats.RejectedRequests += o.Stats.RejectedRequests
}
