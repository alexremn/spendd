package source

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

const canary = "CANARY-PROMPT-DO-NOT-LEAK"

const (
	ctProto = "application/x-protobuf"
	ctJSON  = "application/json"
)

// capture is a running serve on a loopback port.
type capture struct {
	url    string
	cancel context.CancelFunc
	done   chan error
	batch  Batch
	log    bytes.Buffer
}

func startCapture(t *testing.T) *capture {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return startCaptureOn(t, ln)
}

func startCaptureOn(t *testing.T, ln net.Listener) *capture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := &capture{url: "http://" + ln.Addr().String(), cancel: cancel, done: make(chan error, 1)}
	go func() { c.done <- serve(ctx, ln, &c.batch, &c.log) }()
	return c
}

// stop cancels the capture and waits for serve to return. c.batch and c.log are safe to
// read afterwards.
func (c *capture) stop(t *testing.T) error {
	t.Helper()
	c.cancel()
	select {
	case err := <-c.done:
		return err
	case <-time.After(shutdownTimeout + 5*time.Second):
		t.Fatal("serve did not return after cancel")
		return nil
	}
}

type response struct {
	status      int
	contentType string
	allow       string
	body        []byte
}

func post(t *testing.T, url, contentType, encoding string, body []byte) response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	return do(t, req)
}

func do(t *testing.T, req *http.Request) response {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response{resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Allow"), body}
}

// testTraces is one request with a usage span and its non-GenAI parent.
func testTraces() ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "checkout-api")
	spans := rs.ScopeSpans().AppendEmpty().Spans()
	parent := spans.AppendEmpty()
	parent.SetTraceID(pcommon.TraceID{1})
	parent.SetSpanID(pcommon.SpanID{1})
	sp := spans.AppendEmpty()
	sp.SetTraceID(pcommon.TraceID{1})
	sp.SetSpanID(pcommon.SpanID{2})
	sp.SetParentSpanID(pcommon.SpanID{1})
	sp.SetEndTimestamp(pcommon.NewTimestampFromTime(time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)))
	sp.Attributes().PutStr("gen_ai.provider.name", "anthropic")
	sp.Attributes().PutInt("gen_ai.usage.input_tokens", 100)
	sp.Attributes().PutStr("gen_ai.input.messages", canary)
	return td
}

func tracesProto(t *testing.T) []byte {
	t.Helper()
	raw, err := (&ptrace.ProtoMarshaler{}).MarshalTraces(testTraces())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func tracesJSONBody(t *testing.T) []byte {
	t.Helper()
	raw, err := (&ptrace.JSONMarshaler{}).MarshalTraces(testTraces())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func metricsJSONBody(t *testing.T) []byte {
	t.Helper()
	md := pmetric.NewMetrics()
	m := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	m.SetName("gen_ai.client.inference.usage.input_tokens")
	sum := m.SetEmptySum()
	sum.SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	sum.SetIsMonotonic(true)
	sum.DataPoints().AppendEmpty().SetIntValue(100)
	raw, err := (&pmetric.JSONMarshaler{}).MarshalMetrics(md)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func gzipped(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReceiveAccepts(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		contentType string
		encoding    string
		body        func(*testing.T) []byte
		wantCT      string
		wantBody    string
		wantSpans   int
	}{
		{"protobuf traces", pathTraces, ctProto, "", tracesProto, ctProto, "", 1},
		{"json traces", pathTraces, ctJSON, "", tracesJSONBody, ctJSON, "{}", 1},
		{"json traces with media type parameters", pathTraces, "application/json; charset=utf-8", "", tracesJSONBody, ctJSON, "{}", 1},
		{"gzip protobuf traces", pathTraces, ctProto, "gzip", func(t *testing.T) []byte { return gzipped(t, tracesProto(t)) }, ctProto, "", 1},
		{"identity protobuf traces", pathTraces, ctProto, "identity", tracesProto, ctProto, "", 1},
		{"json metrics", pathMetrics, ctJSON, "", metricsJSONBody, ctJSON, "{}", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := startCapture(t)
			got := post(t, c.url+tt.path, tt.contentType, tt.encoding, tt.body(t))
			if err := c.stop(t); err != nil {
				t.Fatalf("serve: %v", err)
			}

			// An empty export response is zero bytes in protobuf and {} in JSON.
			if got.status != http.StatusOK || got.contentType != tt.wantCT || string(got.body) != tt.wantBody {
				t.Fatalf("response = %d %q %q, want 200 %q %q", got.status, got.contentType, got.body, tt.wantCT, tt.wantBody)
			}
			if c.batch.Stats.Payloads != 1 {
				t.Errorf("Payloads = %d, want 1", c.batch.Stats.Payloads)
			}
			if tt.path == pathTraces {
				if len(c.batch.Spans) != tt.wantSpans || len(c.batch.Links) != 2 {
					t.Errorf("got %d spans, %d links, want %d spans, 2 links", len(c.batch.Spans), len(c.batch.Links), tt.wantSpans)
				}
			}
			if strings.Contains(fmt.Sprintf("%+v", c.batch), canary) || strings.Contains(c.log.String(), canary) {
				t.Error("content attribute leaked into the batch or the log")
			}
		})
	}
}

func TestReceiveDiscardsLogsUndecoded(t *testing.T) {
	c := startCapture(t)
	// Claims gzip but is not: logs must be drained, never decompressed or decoded.
	got := post(t, c.url+pathLogs, ctProto, "gzip", []byte("not otlp "+canary))
	if err := c.stop(t); err != nil {
		t.Fatalf("serve: %v", err)
	}

	if got.status != http.StatusOK || got.contentType != ctProto || len(got.body) != 0 {
		t.Fatalf("response = %d %q %q, want 200 %q with an empty body", got.status, got.contentType, got.body, ctProto)
	}
	want := Batch{Stats: Stats{LogPayloads: 1}}
	if !reflect.DeepEqual(c.batch, want) {
		t.Errorf("batch = %+v, want %+v", c.batch, want)
	}
	if strings.Contains(c.log.String(), canary) {
		t.Error("log payload leaked into the log")
	}
}

func TestReceiveRejects(t *testing.T) {
	tests := []struct {
		name        string
		method      string
		path        string
		contentType string
		encoding    string
		body        []byte
		want        int
	}{
		{"unknown path", http.MethodPost, "/v1/profiles", ctProto, "", nil, http.StatusNotFound},
		{"GET traces", http.MethodGet, pathTraces, "", "", nil, http.StatusMethodNotAllowed},
		{"GET logs", http.MethodGet, pathLogs, "", "", nil, http.StatusMethodNotAllowed},
		{"wrong content type", http.MethodPost, pathTraces, "text/plain", "", []byte("{}"), http.StatusUnsupportedMediaType},
		{"missing content type", http.MethodPost, pathMetrics, "", "", []byte("{}"), http.StatusUnsupportedMediaType},
		{"wrong content type on logs", http.MethodPost, pathLogs, "text/plain", "", []byte("x"), http.StatusUnsupportedMediaType},
		{"unsupported content encoding", http.MethodPost, pathTraces, ctProto, "br", []byte("x"), http.StatusUnsupportedMediaType},
		{"malformed protobuf", http.MethodPost, pathTraces, ctProto, "", append([]byte{0x0a, 0x7f}, canary...), http.StatusBadRequest},
		{"malformed protobuf metrics", http.MethodPost, pathMetrics, ctProto, "", append([]byte{0x0a, 0x7f}, canary...), http.StatusBadRequest},
		{"malformed json", http.MethodPost, pathTraces, ctJSON, "", []byte(`{"resourceSpans":[{"resource":` + canary + `}]}`), http.StatusBadRequest},
		{"wrongly typed json", http.MethodPost, pathMetrics, ctJSON, "", []byte(`{"resourceMetrics":"` + canary + `"}`), http.StatusBadRequest},
		{"malformed gzip", http.MethodPost, pathTraces, ctProto, "gzip", []byte(canary), http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := startCapture(t)
			req, err := http.NewRequest(tt.method, c.url+tt.path, bytes.NewReader(tt.body))
			if err != nil {
				t.Fatal(err)
			}
			if tt.contentType != "" {
				req.Header.Set("Content-Type", tt.contentType)
			}
			if tt.encoding != "" {
				req.Header.Set("Content-Encoding", tt.encoding)
			}
			got := do(t, req)
			if err := c.stop(t); err != nil {
				t.Fatalf("serve: %v", err)
			}

			if got.status != tt.want {
				t.Fatalf("status = %d, want %d (body %q)", got.status, tt.want, got.body)
			}
			if tt.want == http.StatusMethodNotAllowed && got.allow != http.MethodPost {
				t.Errorf("Allow = %q, want POST", got.allow)
			}
			if strings.Contains(string(got.body), canary) || strings.Contains(c.log.String(), canary) {
				t.Errorf("payload leaked: response %q, log %q", got.body, c.log.String())
			}
			if !reflect.DeepEqual(c.batch, Batch{}) {
				t.Errorf("rejected request reached the batch: %+v", c.batch)
			}
		})
	}
}

// gzipBomb inflates to mib MiB of zeros. It repeats one compressed MiB as concatenated
// gzip members (valid gzip), so it is cheap to build and about 1 KiB per MiB on the wire.
func gzipBomb(t *testing.T, mib int) []byte {
	t.Helper()
	return bytes.Repeat(gzipped(t, make([]byte, 1<<20)), mib)
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func TestReadBodyStopsInflatingAtLimit(t *testing.T) {
	bomb := gzipBomb(t, 4*maxDecodedBytes>>20)
	body := &countingReader{r: bytes.NewReader(bomb)}
	req := httptest.NewRequest(http.MethodPost, pathTraces, body)
	req.Header.Set("Content-Encoding", "gzip")

	if _, status := readBody(httptest.NewRecorder(), req); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", status)
	}
	if body.n > len(bomb)/2 {
		t.Errorf("read %d of %d compressed bytes: inflation did not stop at the limit", body.n, len(bomb))
	}
}

func TestReceiveSizeLimits(t *testing.T) {
	bomb := gzipBomb(t, maxDecodedBytes>>20+1)
	if len(bomb) >= maxWireBytes {
		t.Fatalf("bomb is %d bytes on the wire, must be under the wire limit", len(bomb))
	}
	overWire := make([]byte, maxWireBytes+1)
	tests := []struct {
		name     string
		path     string
		encoding string
		body     []byte
	}{
		{"over the wire limit", pathTraces, "", overWire},
		{"logs over the wire limit", pathLogs, "", overWire},
		{"inflates past the decompressed limit", pathTraces, "gzip", bomb},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := startCapture(t)
			got := post(t, c.url+tt.path, ctProto, tt.encoding, tt.body)
			if err := c.stop(t); err != nil {
				t.Fatalf("serve: %v", err)
			}
			if got.status != http.StatusRequestEntityTooLarge {
				t.Errorf("status = %d, want 413", got.status)
			}
		})
	}
}

func TestReceiveConcurrentRequests(t *testing.T) {
	const n = 50
	c := startCapture(t)
	body := tracesProto(t)
	// With keep-alives, concurrent requests race dials and leave connections that never
	// send a request; Shutdown treats those as active for 5s, which is not under test here.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	statuses := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			req, err := http.NewRequest(http.MethodPost, c.url+pathTraces, bytes.NewReader(body))
			if err != nil {
				return
			}
			req.Header.Set("Content-Type", ctProto)
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			resp.Body.Close()
			statuses[i] = resp.StatusCode
		})
	}
	wg.Wait()
	if err := c.stop(t); err != nil {
		t.Fatalf("serve: %v", err)
	}

	for i, s := range statuses {
		if s != http.StatusOK {
			t.Errorf("request %d: status %d, want 200", i, s)
		}
	}
	if c.batch.Stats.Payloads != n || len(c.batch.Spans) != n || c.batch.Stats.SpansSeen != 2*n {
		t.Errorf("Payloads = %d, spans = %d, SpansSeen = %d, want %d, %d, %d",
			c.batch.Stats.Payloads, len(c.batch.Spans), c.batch.Stats.SpansSeen, n, n, 2*n)
	}
}

func TestReceiveStopsOnCancel(t *testing.T) {
	c := startCapture(t)
	// Leaves an idle keep-alive connection that shutdown must not wait for.
	if got := post(t, c.url+pathTraces, ctProto, "", tracesProto(t)); got.status != http.StatusOK {
		t.Fatalf("status = %d, want 200", got.status)
	}

	start := time.Now()
	if err := c.stop(t); err != nil {
		t.Fatalf("serve = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Errorf("serve took %v to return after cancel, want < 2s", elapsed)
	}
	if !strings.Contains(c.log.String(), "accepted 1 requests (2 spans") {
		t.Errorf("summary missing from log:\n%s", c.log.String())
	}
	if strings.Contains(c.log.String(), "WARNING") {
		t.Errorf("loopback capture logged a warning:\n%s", c.log.String())
	}
}

// fakeAddr reports a public address while actually listening on loopback.
type fakeAddr struct {
	net.Listener
	addr net.Addr
}

func (l fakeAddr) Addr() net.Addr { return l.addr }

func TestReceiveWarnsOnNonLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := startCaptureOn(t, fakeAddr{ln, &net.TCPAddr{IP: net.IPv4zero, Port: 4318}})
	if err := c.stop(t); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if !strings.Contains(c.log.String(), "WARNING: 0.0.0.0:4318 is not a loopback address") {
		t.Errorf("no warning for a non-loopback bind:\n%s", c.log.String())
	}
}

func TestIsLoopback(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		{"127.0.0.1", true},
		{"127.1.2.3", true},
		{"::1", true},
		{"0.0.0.0", false},
		{"::", false},
		{"10.0.0.1", false},
		{"192.168.1.10", false},
	}
	for _, tt := range tests {
		if got := isLoopback(&net.TCPAddr{IP: net.ParseIP(tt.ip)}); got != tt.want {
			t.Errorf("isLoopback(%s) = %v, want %v", tt.ip, got, tt.want)
		}
	}
	if isLoopback(&net.UnixAddr{Name: "/tmp/sock", Net: "unix"}) {
		t.Error("a unix socket is not a TCP loopback address")
	}
}

func TestReceiveListenError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// Already cancelled: if listening wrongly succeeds, Receive returns nil at once.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Receive(ctx, ln.Addr().String(), &Batch{}, io.Discard); err == nil {
		t.Fatal("Receive on an address in use returned nil, want an error")
	}
}

func TestReceiveReturnsAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var log bytes.Buffer
	if err := Receive(ctx, "127.0.0.1:0", &Batch{}, &log); err != nil {
		t.Fatalf("Receive = %v, want nil", err)
	}
	if !strings.Contains(log.String(), "otlp-http: receiving on http://127.0.0.1:") {
		t.Errorf("start line missing from log:\n%s", log.String())
	}
}

func TestServeListenerFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if err := serve(context.Background(), ln, &Batch{}, io.Discard); err == nil {
		t.Fatal("serve on a closed listener returned nil, want an error")
	}
}

func TestReceiverFull(t *testing.T) {
	// Link holds no pointers and the pages stay untouched, so this costs little real memory.
	var log bytes.Buffer
	rc := &receiver{log: &log, batch: Batch{Links: make([]Link, maxRecords)}}
	h := rc.routes()
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, pathTraces, bytes.NewReader(tracesProto(t)))
		req.Header.Set("Content-Type", ctProto)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503 once the capture is full", w.Code)
		}
	}
	if n := strings.Count(log.String(), "capture full"); n != 1 {
		t.Errorf("logged %q %d times, want once", "capture full", n)
	}
	if rc.batch.Stats.Payloads != 0 {
		t.Errorf("Payloads = %d, want 0: rejected requests must not be merged", rc.batch.Stats.Payloads)
	}
}

func TestReceiverDropsDataAfterClose(t *testing.T) {
	rc := &receiver{log: io.Discard}
	var b Batch
	rc.closeInto(&b)
	if rc.add(&Batch{Spans: []Span{{}}, Stats: Stats{Payloads: 1}}) {
		t.Error("add after close returned true, want false")
	}
	if !reflect.DeepEqual(b, Batch{}) || len(rc.batch.Spans) != 0 {
		t.Errorf("data merged after close: caller batch %+v, capture %+v", b, rc.batch)
	}
}

func TestMergeAddsEveryStat(t *testing.T) {
	// Fails when a Stats field is added without being merged.
	var b, o Batch
	ov := reflect.ValueOf(&o.Stats).Elem()
	for i := range ov.NumField() {
		ov.Field(i).SetInt(int64(i + 1))
	}
	b.merge(&o)
	b.merge(&o)
	bv := reflect.ValueOf(b.Stats)
	for i := range bv.NumField() {
		if got, want := bv.Field(i).Int(), int64(2*(i+1)); got != want {
			t.Errorf("Stats.%s = %d after two merges, want %d", bv.Type().Field(i).Name, got, want)
		}
	}
}
