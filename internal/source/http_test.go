package source

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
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
		{"GZIP in capitals", pathTraces, ctProto, "GZIP", func(t *testing.T) []byte { return gzipped(t, tracesProto(t)) }, ctProto, "", 1},
		{"x-gzip", pathTraces, ctProto, "x-gzip", func(t *testing.T) []byte { return gzipped(t, tracesProto(t)) }, ctProto, "", 1},
		{"Identity in mixed case", pathTraces, ctProto, "Identity", tracesProto, ctProto, "", 1},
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
		// Refused trace and metric requests may have held usage, so they are counted.
		// Wrong paths and methods are not OTLP exports, and logs never hold usage.
		wantRejected int
	}{
		{"unknown path", http.MethodPost, "/v1/profiles", ctProto, "", nil, http.StatusNotFound, 0},
		{"GET traces", http.MethodGet, pathTraces, "", "", nil, http.StatusMethodNotAllowed, 0},
		{"GET logs", http.MethodGet, pathLogs, "", "", nil, http.StatusMethodNotAllowed, 0},
		{"wrong content type", http.MethodPost, pathTraces, "text/plain", "", []byte("{}"), http.StatusUnsupportedMediaType, 1},
		{"missing content type", http.MethodPost, pathMetrics, "", "", []byte("{}"), http.StatusUnsupportedMediaType, 1},
		{"wrong content type on logs", http.MethodPost, pathLogs, "text/plain", "", []byte("x"), http.StatusUnsupportedMediaType, 0},
		{"unsupported content encoding", http.MethodPost, pathTraces, ctProto, "br", []byte("x"), http.StatusUnsupportedMediaType, 1},
		{"malformed protobuf", http.MethodPost, pathTraces, ctProto, "", append([]byte{0x0a, 0x7f}, canary...), http.StatusBadRequest, 1},
		{"malformed protobuf metrics", http.MethodPost, pathMetrics, ctProto, "", append([]byte{0x0a, 0x7f}, canary...), http.StatusBadRequest, 1},
		{"malformed json", http.MethodPost, pathTraces, ctJSON, "", []byte(`{"resourceSpans":[{"resource":` + canary + `}]}`), http.StatusBadRequest, 1},
		{"wrongly typed json", http.MethodPost, pathMetrics, ctJSON, "", []byte(`{"resourceMetrics":"` + canary + `"}`), http.StatusBadRequest, 1},
		{"malformed gzip", http.MethodPost, pathTraces, ctProto, "gzip", []byte(canary), http.StatusBadRequest, 1},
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
			if want := (Batch{Stats: Stats{RejectedRequests: tt.wantRejected}}); !reflect.DeepEqual(c.batch, want) {
				t.Errorf("batch = %+v, want %+v", c.batch, want)
			}
		})
	}
}

func TestReceiverCountsUnreadableBody(t *testing.T) {
	rc := newReceiver(io.Discard)
	w := httptest.NewRecorder()
	rc.routes(false).ServeHTTP(w, protoRequest(t, iotest.ErrReader(errors.New("connection reset"))))
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
	if want := (Stats{RejectedRequests: 1}); rc.batch.Stats != want {
		t.Errorf("stats = %+v, want %+v", rc.batch.Stats, want)
	}
}

// Clients that never finish sending their body must not keep others from being decoded.
func TestReceiveDecodesWhileBodiesStall(t *testing.T) {
	c := startCapture(t)
	var stalled sync.WaitGroup
	defer stalled.Wait()
	for range maxInFlight + 1 {
		pr, pw := io.Pipe()
		defer pw.CloseWithError(errors.New("client gave up"))
		req, err := http.NewRequest(http.MethodPost, c.url+pathTraces, pr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", ctProto)
		stalled.Go(func() {
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		})
	}
	time.Sleep(100 * time.Millisecond) // let the stalled requests reach the handler

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(c.url+pathTraces, ctProto, bytes.NewReader(tracesProto(t)))
	if err != nil {
		t.Fatalf("request behind stalled bodies: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

func TestReceiveBoundsBodiesReadAtOnce(t *testing.T) {
	c := startCapture(t)
	var stalled sync.WaitGroup
	defer stalled.Wait()
	writers := make([]*io.PipeWriter, 0, maxBodyReads)
	for range maxBodyReads {
		pr, pw := io.Pipe()
		writers = append(writers, pw)
		defer pw.CloseWithError(errors.New("client gave up"))
		req, err := http.NewRequest(http.MethodPost, c.url+pathTraces, pr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", ctProto)
		stalled.Go(func() {
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		})
	}
	// Requests are answered until all the stalled ones have reached the handler, then none is.
	short := &http.Client{Timeout: 2 * time.Second} // long enough that a busy machine does not look blocked
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		resp, err := short.Post(c.url+pathTraces, ctProto, bytes.NewReader(tracesProto(t)))
		if err != nil {
			break
		}
		resp.Body.Close()
		if time.Now().After(deadline) {
			t.Fatalf("a body was read while %d others were being read: status %d", maxBodyReads, resp.StatusCode)
		}
	}
	writers[0].Close() // one stalled sender finishes its (empty) body

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(c.url+pathTraces, ctProto, bytes.NewReader(tracesProto(t)))
	if err != nil {
		t.Fatalf("request after a reader freed up: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

// gzipBomb inflates to mib MiB of zeros. It repeats one compressed MiB as concatenated
// gzip members (valid gzip), so it is cheap to build and about 1 KiB per MiB on the wire.
func gzipBomb(t *testing.T, mib int) []byte {
	t.Helper()
	return bytes.Repeat(gzipped(t, make([]byte, 1<<20)), mib)
}

// countingReader counts the bytes read through it; tests read the count from another goroutine.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func TestInflateStopsAtLimit(t *testing.T) {
	bomb := gzipBomb(t, 4*maxDecodedBytes>>20)
	body := &countingReader{r: bytes.NewReader(bomb)}

	if _, status := inflate(body); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", status)
	}
	if n := body.n.Load(); n > int64(len(bomb)/2) {
		t.Errorf("read %d of %d compressed bytes: inflation did not stop at the limit", n, len(bomb))
	}
}

func TestReceiveSizeLimits(t *testing.T) {
	bomb := gzipBomb(t, maxDecodedBytes>>20+1)
	if len(bomb) >= maxWireBytes {
		t.Fatalf("bomb is %d bytes on the wire, must be under the wire limit", len(bomb))
	}
	overWire := make([]byte, maxWireBytes+1)
	tests := []struct {
		name         string
		path         string
		encoding     string
		body         []byte
		wantRejected int // logs never hold usage, so a refused log request is not counted
	}{
		{"over the wire limit", pathTraces, "", overWire, 1},
		{"logs over the wire limit", pathLogs, "", overWire, 0},
		{"inflates past the decompressed limit", pathTraces, "gzip", bomb, 1},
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
			if want := (Stats{RejectedRequests: tt.wantRejected}); c.batch.Stats != want {
				t.Errorf("stats = %+v, want %+v", c.batch.Stats, want)
			}
			if gotLine := strings.Contains(c.log.String(), "REJECTED 1 requests"); gotLine != (tt.wantRejected > 0) {
				t.Errorf("summary reports rejected requests = %v, want %v:\n%s", gotLine, tt.wantRejected > 0, c.log.String())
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
	for _, want := range []string{
		"WARNING: 0.0.0.0:4318 is not a loopback address",
		"unauthenticated and plaintext",
		"add fake usage to the result",
		"exhaust this process's memory",
	} {
		if !strings.Contains(c.log.String(), want) {
			t.Errorf("warning for a non-loopback bind lacks %q:\n%s", want, c.log.String())
		}
	}
}

func TestLoopbackHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{"localhost", true},
		{"localhost:4318", true},
		{"LocalHost:4318", true},
		{"127.0.0.1:4318", true},
		{"[::1]:4318", true},
		{"[::1]", true},
		{"127.0.0.2", true},
		{"evil.example", false},
		{"evil.example:4318", false},
		{"localhost.evil.example:4318", false},
		{"", false},
		{"10.0.0.5:4318", false},
	}
	for _, tt := range tests {
		if got := loopbackHost(tt.host); got != tt.want {
			t.Errorf("loopbackHost(%q) = %v, want %v", tt.host, got, tt.want)
		}
	}
}

func TestReceiveRefusesForeignHostOnLoopback(t *testing.T) {
	c := startCapture(t)
	req, err := http.NewRequest(http.MethodPost, c.url+pathTraces, bytes.NewReader(tracesProto(t)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", ctProto)
	req.Host = "evil.example:4318" // what a browser sends after DNS rebinding
	got := do(t, req)
	if err := c.stop(t); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if got.status != http.StatusForbidden || string(got.body) != "forbidden host\n" {
		t.Errorf("response = %d %q, want 403 %q", got.status, got.body, "forbidden host\n")
	}
	if !reflect.DeepEqual(c.batch, Batch{}) {
		t.Errorf("refused request reached the batch: %+v", c.batch)
	}
}

func TestReceiverChecksHostOnlyWhenAsked(t *testing.T) {
	// httptest requests carry Host example.com.
	for _, checkHost := range []bool{true, false} {
		w := httptest.NewRecorder()
		newReceiver(io.Discard).routes(checkHost).ServeHTTP(w, protoRequest(t, bytes.NewReader(tracesProto(t))))
		want := http.StatusOK
		if checkHost {
			want = http.StatusForbidden
		}
		if w.Code != want {
			t.Errorf("checkHost %v: status %d, want %d", checkHost, w.Code, want)
		}
	}
}

func protoRequest(t *testing.T, body io.Reader) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, pathTraces, body)
	req.Header.Set("Content-Type", ctProto)
	return req
}

// fillSlots occupies every decode slot, as maxInFlight slow requests would.
func fillSlots(rc *receiver) {
	for range maxInFlight {
		rc.slots <- struct{}{}
	}
}

func TestReceiverWaitsForAFreeSlot(t *testing.T) {
	rc := newReceiver(io.Discard)
	fillSlots(rc)
	body := &countingReader{r: bytes.NewReader(tracesProto(t))}
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		rc.routes(false).ServeHTTP(w, protoRequest(t, body))
	}()

	select {
	case <-done:
		t.Fatalf("request finished with status %d while every slot was taken, want it to wait", w.Code)
	case <-time.After(100 * time.Millisecond):
	}
	rc.mu.Lock()
	decoded := rc.batch.Stats.Payloads
	rc.mu.Unlock()
	if decoded != 0 {
		t.Fatal("request decoded before getting a slot")
	}
	<-rc.slots // one slow request finishes
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("request still waiting after a slot was freed")
	}
	if w.Code != http.StatusOK || rc.batch.Stats.Payloads != 1 || len(rc.batch.Spans) != 1 {
		t.Errorf("status %d, payloads %d, spans %d; want 200, 1, 1", w.Code, rc.batch.Stats.Payloads, len(rc.batch.Spans))
	}
	if len(rc.slots) != maxInFlight-1 {
		t.Errorf("%d slots taken after the request, want %d: the request must release its slot", len(rc.slots), maxInFlight-1)
	}
}

func TestReceiverStopsWaitingWhenRequestIsCancelled(t *testing.T) {
	rc := newReceiver(io.Discard)
	fillSlots(rc)
	ctx, cancel := context.WithCancel(context.Background())
	body := &countingReader{r: bytes.NewReader(tracesProto(t))}
	done := make(chan struct{})
	go func() {
		defer close(done)
		rc.routes(false).ServeHTTP(httptest.NewRecorder(), protoRequest(t, body).WithContext(ctx))
	}()

	time.Sleep(50 * time.Millisecond) // let it start waiting
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler still waiting after its request was cancelled")
	}
	// The client gave up: whatever usage it sent is missing, so it counts as refused.
	if want := (Batch{Stats: Stats{RejectedRequests: 1}}); !reflect.DeepEqual(rc.batch, want) {
		t.Errorf("batch = %+v, want %+v: a cancelled request is counted, never decoded", rc.batch, want)
	}
	if len(rc.slots) != maxInFlight {
		t.Errorf("%d slots taken, want %d: a request that never got a slot must not free one", len(rc.slots), maxInFlight)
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
	rc := newReceiver(&log)
	rc.batch.Links = make([]Link, maxRecords)
	h := rc.routes(false)
	for range 2 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, protoRequest(t, bytes.NewReader(tracesProto(t))))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503 once the capture is full", w.Code)
		}
	}
	// Log payloads hold no records: still taken, and not counted as rejected.
	logs := httptest.NewRequest(http.MethodPost, pathLogs, strings.NewReader("x"))
	logs.Header.Set("Content-Type", ctProto)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, logs)
	if w.Code != http.StatusOK {
		t.Errorf("logs status = %d, want 200 when full", w.Code)
	}

	if n := strings.Count(log.String(), "capture full"); n != 1 {
		t.Errorf("logged %q %d times, want once", "capture full", n)
	}
	if want := (Stats{RejectedRequests: 2, LogPayloads: 1}); rc.batch.Stats != want {
		t.Errorf("stats = %+v, want %+v: refused requests are counted, not merged", rc.batch.Stats, want)
	}
}

func TestReceiverRefusesRequestThatWouldOverfill(t *testing.T) {
	// tracesProto holds 3 records: 2 links and 1 usage span.
	tests := []struct {
		name       string
		held       int
		wantStatus int
		wantStats  Stats
	}{
		{"fills the capture exactly", maxRecords - 3, http.StatusOK, Stats{Payloads: 1, SpansSeen: 2}},
		{"one record too many", maxRecords - 2, http.StatusServiceUnavailable, Stats{RejectedRequests: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rc := newReceiver(io.Discard)
			rc.batch.Links = make([]Link, tt.held)
			w := httptest.NewRecorder()
			rc.routes(false).ServeHTTP(w, protoRequest(t, bytes.NewReader(tracesProto(t))))
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if rc.batch.Stats != tt.wantStats {
				t.Errorf("stats = %+v, want %+v", rc.batch.Stats, tt.wantStats)
			}
			if held := len(rc.batch.Links) + len(rc.batch.Spans) + len(rc.batch.Points); held > maxRecords {
				t.Errorf("capture holds %d records, over the %d limit", held, maxRecords)
			}
		})
	}
}

func TestReceiverDropsDataAfterClose(t *testing.T) {
	rc := newReceiver(io.Discard)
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
