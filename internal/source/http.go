package source

import (
	"bytes"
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
// maxInFlight requests decoding at once. Bodies as sent are read before a decode slot is
// taken, at most maxBodyReads at a time. The file path applies
// maxDecodedBytes to each request too.
const (
	maxWireBytes    = 4 << 20  // request body as sent, possibly compressed
	maxDecodedBytes = 16 << 20 // request body after decompression
)

// maxRecords bounds the links + spans + points a capture holds. The costliest record is a
// Point: 232 bytes plus up to eight strings clipped to maxValueBytes (256), 2,280 bytes in
// all (a usage span is 2,624 bytes but takes two records, with its link). So a full
// capture holds at most about 2.3 GB, plus up to a quarter more of the 232 bytes per record
// while a slice grows. Typical records are a 32-byte link or a span with short strings.
const maxRecords = 1_000_000

const (
	maxInFlight = 2 // requests decompressing or decoding a body at once
	// maxBodyReads bodies are read at once, each up to maxWireBytes (about 1.4 times that
	// with the buffer's growth): about 90 MiB in all, whatever the number of connections.
	// ponytail: senders that stall hold a read until ReadTimeout; a per-peer limit would
	// keep one peer from holding them all.
	maxBodyReads    = 16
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
		line += fmt.Sprintf("; REJECTED %d requests (capture full, too large, unsupported, malformed or unreadable): the result may be incomplete", s.RejectedRequests)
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
	reads chan struct{} // semaphore of maxBodyReads: bodies held while they arrive

	mu     sync.Mutex
	batch  Batch
	closed bool // the batch was handed to serve's caller; later data is dropped
	full   bool // maxRecords reached and logged
}

func newReceiver(log io.Writer) *receiver {
	return &receiver{log: log, slots: make(chan struct{}, maxInFlight), reads: make(chan struct{}, maxBodyReads)}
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

// export decodes a trace or metric export request. Every refusal is counted: the request
// may have held usage.
func (rc *receiver) export(proto, json decodeFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mediaType, ok := encodingOf(r)
		gzipped, known := compressionOf(r)
		if !ok || !known {
			rc.reject()
			fail(w, http.StatusUnsupportedMediaType)
			return
		}
		// The body as sent is read before taking a slot, so clients that stall while
		// sending cannot hold one; decompressing and decoding are what cost memory. Reads
		// are bounded on their own, so open connections cannot hold unbounded memory.
		select {
		case rc.reads <- struct{}{}:
		case <-r.Context().Done():
			rc.reject()
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWireBytes))
		<-rc.reads
		if err != nil {
			rc.reject()
			fail(w, statusOf(err))
			return
		}
		// Wait for a slot rather than refuse: an exporter answered 503 may drop the batch,
		// and a short capture would never see it again.
		select {
		case rc.slots <- struct{}{}:
			defer func() { <-rc.slots }()
		case <-r.Context().Done():
			rc.reject()
			return
		}
		if gzipped {
			var status int
			if body, status = inflate(bytes.NewReader(body)); status != http.StatusOK {
				rc.reject()
				fail(w, status)
				return
			}
		}
		decode := proto
		if mediaType == "application/json" {
			decode = json
		}
		var local Batch
		if decode(&local, body) != nil {
			rc.reject()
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

// compressionOf reports whether the request body is gzip-compressed, and whether its
// Content-Encoding is supported at all.
func compressionOf(r *http.Request) (gzipped, ok bool) {
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))) {
	case "", "identity":
		return false, true
	case "gzip", "x-gzip":
		return true, true
	}
	return false, false
}

// inflate decompresses a gzip body within the decompressed size limit.
func inflate(body io.Reader) ([]byte, int) {
	zr, err := gzip.NewReader(body)
	if err != nil {
		return nil, http.StatusBadRequest
	}
	defer zr.Close()
	// One byte past the limit tells "exactly at the limit" from "over it" without
	// inflating more of a compression bomb.
	data, err := io.ReadAll(io.LimitReader(zr, maxDecodedBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest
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

// add merges local into the capture. It reports false when the capture is closed, or when
// local's records would take it past maxRecords; log payloads and empty requests cost no
// memory and are taken.
func (rc *receiver) add(local *Batch) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.closed {
		return false
	}
	held := len(rc.batch.Links) + len(rc.batch.Spans) + len(rc.batch.Points)
	if n := len(local.Links) + len(local.Spans) + len(local.Points); n > 0 && held+n > maxRecords {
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

// reject counts a trace or metric request refused or abandoned although it may have held
// usage, so the analysis can say its result may be incomplete.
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
	b.Stats.TruncatedRequests += o.Stats.TruncatedRequests
	b.Stats.EmptyFiles += o.Stats.EmptyFiles
}
