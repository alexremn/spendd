package source

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// OTLP JSON building blocks.
const (
	traceHex = "0a000000000000000000000000000001"
	rootHex  = "1000000000000001"
	spanHex  = "1000000000000002"
	// 2026-11-10T10:00:03Z
	endNanos = "1794304803000000000"
	// A span ID with a parent and an end time.
	usageFields = `"spanId":"` + spanHex + `","parentSpanId":"` + rootHex + `","endTimeUnixNano":"` + endNanos + `"`
)

var (
	traceID = [16]byte{0x0a, 15: 0x01}
	rootID  = [8]byte{0x10, 7: 0x01}
	spanID  = [8]byte{0x10, 7: 0x02}
	endTime = time.Date(2026, 11, 10, 10, 0, 3, 0, time.UTC)
)

func kv(key, value string) string { return fmt.Sprintf(`{"key":%q,"value":%s}`, key, value) }
func sv(v string) string          { return fmt.Sprintf(`{"stringValue":%q}`, v) }
func iv(n int64) string           { return fmt.Sprintf(`{"intValue":"%d"}`, n) }

// spanJSON builds a span of traceHex from raw JSON fields and attributes.
func spanJSON(fields string, attrs ...string) string {
	return `{"traceId":"` + traceHex + `","name":"op",` + fields + `,"attributes":[` + strings.Join(attrs, ",") + `]}`
}

// tracesRequest builds a trace export request with one resource and one scope.
func tracesRequest(resource []string, spans ...string) string {
	return `{"resourceSpans":[{"resource":{"attributes":[` + strings.Join(resource, ",") +
		`]},"scopeSpans":[{"scope":{"name":"test"},"spans":[` + strings.Join(spans, ",") + `]}]}]}`
}

func extract(t *testing.T, requests ...string) Batch {
	t.Helper()
	var b Batch
	for _, r := range requests {
		if err := b.AddJSON([]byte(r)); err != nil {
			t.Fatalf("AddJSON: %v", err)
		}
	}
	return b
}

// usageSpan extracts one span with attrs and returns it; it fails unless exactly one
// usage span came out.
func usageSpan(t *testing.T, attrs ...string) Span {
	t.Helper()
	b := extract(t, tracesRequest(nil, spanJSON(usageFields, attrs...)))
	if len(b.Spans) != 1 || b.Stats.InvalidSpans != 0 {
		t.Fatalf("got %d spans, %d invalid, want 1 valid span", len(b.Spans), b.Stats.InvalidSpans)
	}
	return b.Spans[0]
}

func TestExtractCurrentNames(t *testing.T) {
	b := extract(t, tracesRequest(
		[]string{
			kv("service.name", sv("checkout-api")),
			kv("service.namespace", sv("shop")),
			kv("k8s.namespace.name", sv("payments")),
			kv("deployment.environment.name", sv("prod")),
			kv("k8s.pod.name", sv("checkout-api-7d9f")),
		},
		spanJSON(usageFields,
			kv("gen_ai.operation.name", sv("chat")),
			kv("gen_ai.provider.name", sv("anthropic")),
			kv("gen_ai.request.model", sv("claude-sonnet-5-5")),
			kv("gen_ai.response.model", sv("claude-sonnet-5-5-20261001")),
			kv("gen_ai.response.id", sv("msg_01A")),
			kv("gen_ai.usage.input_tokens", iv(120000)),
			kv("gen_ai.usage.output_tokens", iv(9000)),
			kv("gen_ai.usage.cache_read.input_tokens", iv(80000)),
			kv("gen_ai.usage.cache_write.input_tokens", iv(10000)),
			kv("gen_ai.usage.reasoning.output_tokens", iv(3000)),
		)))

	want := Span{
		Link:          Link{Trace: traceID, Span: spanID, Parent: rootID},
		Resource:      Resource{ServiceName: "checkout-api", ServiceNamespace: "shop", K8sNamespace: "payments", Environment: "prod"},
		Operation:     "chat",
		Provider:      "anthropic",
		RequestModel:  "claude-sonnet-5-5",
		ResponseModel: "claude-sonnet-5-5-20261001",
		ResponseID:    "msg_01A",
		End:           endTime,
		Tokens:        Tokens{Input: 120000, Output: 9000, CacheRead: 80000, CacheWrite: 10000, Reasoning: 3000},
	}
	if len(b.Spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(b.Spans))
	}
	got := b.Spans[0]
	if got.Emitter == ([16]byte{}) {
		t.Error("Emitter is not set")
	}
	got.Emitter = [16]byte{}
	// == also compares the location: End must be UTC, not the local zone AsTime returns.
	if got != want {
		t.Errorf("span =\n%+v\nwant\n%+v", got, want)
	}
}

// oneUsage is the smallest attribute set that makes a usage span.
var oneUsage = kv("gen_ai.usage.input_tokens", iv(1))

func TestExtractEmitter(t *testing.T) {
	scoped := func(resource []string, scope string) [16]byte {
		t.Helper()
		req := `{"resourceSpans":[{"resource":{"attributes":[` + strings.Join(resource, ",") +
			`]},"scopeSpans":[{"scope":` + scope + `,"spans":[` + spanJSON(usageFields, oneUsage) + `]}]}]}`
		b := extract(t, req)
		if len(b.Spans) != 1 {
			t.Fatalf("got %d spans, want 1", len(b.Spans))
		}
		return b.Spans[0].Emitter
	}
	podA := []string{kv("service.name", sv("svc")), kv("k8s.pod.name", sv("svc-a"))}
	podAReordered := []string{podA[1], podA[0]}
	podB := []string{kv("service.name", sv("svc")), kv("k8s.pod.name", sv("svc-b"))}
	const sdk, framework = `{"name":"sdk","version":"1"}`, `{"name":"framework","version":"1"}`

	base := scoped(podA, sdk)
	if scoped(podAReordered, sdk) != base {
		t.Error("the same resource and scope must be one emitter whatever the attribute order")
	}
	for name, other := range map[string][16]byte{
		"another pod":           scoped(podB, sdk),
		"another scope":         scoped(podA, framework),
		"another scope version": scoped(podA, `{"name":"sdk","version":"2"}`),
	} {
		if other == base {
			t.Errorf("%s must be a different emitter", name)
		}
	}
}

func TestExtractClipsLongValues(t *testing.T) {
	long := strings.Repeat("é", 400) // 800 bytes of two-byte runes
	s := usageSpan(t, oneUsage,
		kv("gen_ai.request.model", sv(long)),
		kv("gen_ai.response.id", sv(strings.Repeat("x", maxValueBytes))),
		kv("gen_ai.provider.name", sv("short")))

	if len(s.RequestModel) > maxValueBytes || !strings.HasSuffix(s.RequestModel, "(truncated)") || !utf8.ValidString(s.RequestModel) {
		t.Errorf("long value not clipped to valid UTF-8 within %d bytes: %d bytes, %q...", maxValueBytes, len(s.RequestModel), s.RequestModel[:8])
	}
	if s.ResponseID != strings.Repeat("x", maxValueBytes) {
		t.Errorf("a value of exactly %d bytes must be kept whole", maxValueBytes)
	}
	if s.Provider != "short" {
		t.Errorf("short value changed: %q", s.Provider)
	}

	b := extract(t, tracesRequest([]string{kv("service.name", sv(strings.Repeat("s", 5000)))}, spanJSON(usageFields, oneUsage)))
	if got := b.Spans[0].Resource.ServiceName; len(got) > maxValueBytes {
		t.Errorf("resource attribute not clipped: %d bytes", len(got))
	}
}

func TestExtractBoundsTokenCounts(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		wantValid bool
	}{
		{"the largest accepted count", fmt.Sprintf(`{"intValue":"%d"}`, int64(MaxSpanTokens)), true},
		{"one more than that", fmt.Sprintf(`{"intValue":"%d"}`, int64(MaxSpanTokens)+1), false},
		{"the largest int64", `{"intValue":"9223372036854775807"}`, false},
		{"the largest accepted count as a double", `{"doubleValue":1e12}`, true},
		{"a double above it", `{"doubleValue":1.000001e12}`, false},
		{"a huge double", `{"doubleValue":1e308}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := extract(t, tracesRequest(nil, spanJSON(usageFields, kv("gen_ai.usage.cache_read.input_tokens", tt.value))))
			if valid := len(b.Spans) == 1 && b.Stats.InvalidSpans == 0; valid != tt.wantValid {
				t.Errorf("spans = %d, invalid = %d, want valid = %t", len(b.Spans), b.Stats.InvalidSpans, tt.wantValid)
			}
		})
	}
}

func TestExtractRejectsUsageWithoutSpanID(t *testing.T) {
	const noID = `"endTimeUnixNano":"` + endNanos + `"`
	b := extract(t, tracesRequest(nil, spanJSON(noID, oneUsage), spanJSON(`"spanId":"","endTimeUnixNano":"`+endNanos+`"`, oneUsage)))
	if len(b.Spans) != 0 || b.Stats.InvalidSpans != 2 || len(b.Links) != 0 {
		t.Errorf("spans = %d, invalid = %d, links = %d; want 0, 2, 0: a re-delivered copy could not be recognised",
			len(b.Spans), b.Stats.InvalidSpans, len(b.Links))
	}
}

func TestExtractDeprecatedNames(t *testing.T) {
	tests := []struct {
		name  string
		attrs []string
		want  Span
	}{
		{
			name: "deprecated names only",
			attrs: []string{
				kv("gen_ai.system", sv("openai")),
				kv("gen_ai.usage.prompt_tokens", iv(500)),
				kv("gen_ai.usage.completion_tokens", iv(80)),
				kv("gen_ai.usage.cache_creation.input_tokens", iv(40)),
			},
			want: Span{Provider: "openai", Tokens: Tokens{Input: 500, Output: 80, CacheWrite: 40}, Deprecated: true},
		},
		{
			// opentelemetry-instrumentation-anthropic 0.47.5, from the validation lab's preflight.
			name: "OpenLLMetry's cache names",
			attrs: []string{
				kv("gen_ai.system", sv("Anthropic")),
				kv("gen_ai.usage.prompt_tokens", iv(1629)),
				kv("gen_ai.usage.cache_read_input_tokens", iv(12)),
				kv("gen_ai.usage.cache_creation_input_tokens", iv(1390)),
			},
			want: Span{Provider: "Anthropic", Tokens: Tokens{Input: 1629, CacheRead: 12, CacheWrite: 1390}, Deprecated: true},
		},
		{
			// anthropic 2.8.0's built-in tracing, from the validation lab.
			name: "the Anthropic SDK's 1-hour cache writes",
			attrs: []string{
				kv("gen_ai.usage.input_tokens", iv(1000)), kv("gen_ai.usage.cache_write.input_tokens", iv(900)),
				kv("anthropic.usage.cache_creation.ephemeral_1h_input_tokens", iv(700)),
				kv("anthropic.usage.cache_creation.ephemeral_5m_input_tokens", iv(200)),
			},
			want: Span{Tokens: Tokens{Input: 1000, CacheWrite: 900, CacheWrite1h: 700}},
		},
		{
			name:  "an OpenLLMetry cache name alone is deprecated",
			attrs: []string{kv("gen_ai.usage.input_tokens", iv(100)), kv("gen_ai.usage.cache_read_input_tokens", iv(40))},
			want:  Span{Tokens: Tokens{Input: 100, CacheRead: 40}, Deprecated: true},
		},
		{
			name: "current cache names win over OpenLLMetry's",
			attrs: []string{
				kv("gen_ai.usage.input_tokens", iv(100)),
				kv("gen_ai.usage.cache_read.input_tokens", iv(40)), kv("gen_ai.usage.cache_read_input_tokens", iv(999)),
				kv("gen_ai.usage.cache_write.input_tokens", iv(5)), kv("gen_ai.usage.cache_creation_input_tokens", iv(999)),
			},
			want: Span{Tokens: Tokens{Input: 100, CacheRead: 40, CacheWrite: 5}},
		},
		{
			name:  "deprecated provider with current tokens",
			attrs: []string{kv("gen_ai.system", sv("openai")), kv("gen_ai.usage.input_tokens", iv(5))},
			want:  Span{Provider: "openai", Tokens: Tokens{Input: 5}, Deprecated: true},
		},
		{
			name:  "one deprecated token name",
			attrs: []string{kv("gen_ai.provider.name", sv("openai")), kv("gen_ai.usage.input_tokens", iv(5)), kv("gen_ai.usage.completion_tokens", iv(7))},
			want:  Span{Provider: "openai", Tokens: Tokens{Input: 5, Output: 7}, Deprecated: true},
		},
		{
			name: "current names win over deprecated ones",
			attrs: []string{
				kv("gen_ai.provider.name", sv("anthropic")), kv("gen_ai.system", sv("openai")),
				kv("gen_ai.usage.input_tokens", iv(100)), kv("gen_ai.usage.prompt_tokens", iv(999)),
				kv("gen_ai.usage.output_tokens", iv(10)), kv("gen_ai.usage.completion_tokens", iv(999)),
				kv("gen_ai.usage.cache_write.input_tokens", iv(5)), kv("gen_ai.usage.cache_creation.input_tokens", iv(999)),
			},
			want: Span{Provider: "anthropic", Tokens: Tokens{Input: 100, Output: 10, CacheWrite: 5}},
		},
		{
			name:  "deprecated value is not read when the current name is present",
			attrs: []string{kv("gen_ai.usage.input_tokens", iv(100)), kv("gen_ai.usage.prompt_tokens", sv("garbage"))},
			want:  Span{Tokens: Tokens{Input: 100}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := usageSpan(t, tt.attrs...)
			if got.Provider != tt.want.Provider || got.Tokens != tt.want.Tokens || got.Deprecated != tt.want.Deprecated {
				t.Errorf("got provider %q, tokens %+v, deprecated %v; want %q, %+v, %v",
					got.Provider, got.Tokens, got.Deprecated, tt.want.Provider, tt.want.Tokens, tt.want.Deprecated)
			}
		})
	}
}

// OpenRouter's Broadcast names its cache counts after the input they are part of
// (gen_ai.usage.input_tokens.cached, .cache_write), as seen in a capture on 2026-12-16.
func TestExtractOpenRouterCacheNames(t *testing.T) {
	tests := []struct {
		name  string
		attrs []string
		want  Tokens
	}{
		{
			name:  "cache read",
			attrs: []string{kv("gen_ai.usage.input_tokens", iv(6525)), kv("gen_ai.usage.input_tokens.cached", iv(6511)), kv("gen_ai.usage.input_tokens.cache_write", iv(0))},
			want:  Tokens{Input: 6525, CacheRead: 6511},
		},
		{
			name:  "cache write",
			attrs: []string{kv("gen_ai.usage.input_tokens", iv(6525)), kv("gen_ai.usage.input_tokens.cached", iv(0)), kv("gen_ai.usage.input_tokens.cache_write", iv(6511))},
			want:  Tokens{Input: 6525, CacheWrite: 6511},
		},
		{
			name: "1-hour cache writes",
			attrs: []string{
				kv("gen_ai.usage.input_tokens", iv(6525)), kv("gen_ai.usage.input_tokens.cache_write", iv(6511)),
				kv("gen_ai.usage.input_tokens.cache_write_5m", iv(2511)), kv("gen_ai.usage.input_tokens.cache_write_1h", iv(4000)),
			},
			want: Tokens{Input: 6525, CacheWrite: 6511, CacheWrite1h: 4000},
		},
		{
			name:  "1-hour cache writes count as cache writes when the total says fewer",
			attrs: []string{kv("gen_ai.usage.input_tokens", iv(6525)), kv("gen_ai.usage.input_tokens.cache_write_1h", iv(4000))},
			want:  Tokens{Input: 6525, CacheWrite: 4000, CacheWrite1h: 4000},
		},
		{
			name: "semantic-convention names win",
			attrs: []string{
				oneUsage,
				kv("gen_ai.usage.cache_read.input_tokens", iv(3)), kv("gen_ai.usage.input_tokens.cached", iv(999)),
				kv("gen_ai.usage.cache_write.input_tokens", iv(4)), kv("gen_ai.usage.input_tokens.cache_write", iv(999)),
			},
			want: Tokens{Input: 1, CacheRead: 3, CacheWrite: 4},
		},
		{
			name:  "OpenRouter's name wins over the deprecated one",
			attrs: []string{oneUsage, kv("gen_ai.usage.input_tokens.cache_write", iv(4)), kv("gen_ai.usage.cache_creation.input_tokens", iv(999))},
			want:  Tokens{Input: 1, CacheWrite: 4},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := usageSpan(t, tt.attrs...)
			if got.Tokens != tt.want || got.Deprecated {
				t.Errorf("got tokens %+v, deprecated %v; want %+v, not deprecated", got.Tokens, got.Deprecated, tt.want)
			}
		})
	}
	for _, key := range []string{"gen_ai.usage.input_tokens.cached", "gen_ai.usage.input_tokens.cache_write", "gen_ai.usage.input_tokens.cache_write_1h"} {
		t.Run("invalid "+key, func(t *testing.T) {
			b := extract(t, tracesRequest(nil, spanJSON(usageFields, oneUsage, kv(key, iv(-1)))))
			if len(b.Spans) != 0 || b.Stats.InvalidSpans != 1 {
				t.Errorf("got %d spans, %d invalid, want 0 spans, 1 invalid", len(b.Spans), b.Stats.InvalidSpans)
			}
		})
	}
}

// gen_ai.usage.total_cost is the charge OpenRouter Broadcast reports for a call. An unusable
// value leaves the call out of the cost check but keeps its tokens.
func TestExtractReportedCost(t *testing.T) {
	tests := []struct {
		name  string
		attrs []string
		want  string
	}{
		{"double", []string{kv("gen_ai.usage.total_cost", `{"doubleValue":0.000817275}`)}, "0.000817275"},
		{"double in exponent form", []string{kv("gen_ai.usage.total_cost", `{"doubleValue":1E-7}`)}, "1e-07"},
		{"int", []string{kv("gen_ai.usage.total_cost", iv(0))}, "0"},
		{"absent", nil, ""},
		{"LiteLLM's token costs, without its tool and routing fees", []string{kv("gen_ai.cost.input_cost", `{"doubleValue":0.25}`),
			kv("gen_ai.cost.output_cost", `{"doubleValue":0.5}`), kv("gen_ai.cost.original_cost", `{"doubleValue":0.76}`)}, "0.75"},
		{"only one of LiteLLM's token costs", []string{kv("gen_ai.cost.input_cost", iv(1))}, ""},
		{"an unusable one of LiteLLM's token costs", []string{kv("gen_ai.cost.input_cost", iv(1)), kv("gen_ai.cost.output_cost", iv(-1))}, ""},
		{"OpenRouter's name wins", []string{kv("gen_ai.usage.total_cost", iv(2)), kv("gen_ai.cost.input_cost", iv(3)), kv("gen_ai.cost.output_cost", iv(3))}, "2"},
		{"negative", []string{kv("gen_ai.usage.total_cost", `{"doubleValue":-0.5}`)}, ""},
		{"NaN", []string{kv("gen_ai.usage.total_cost", `{"doubleValue":"NaN"}`)}, ""},
		{"infinity", []string{kv("gen_ai.usage.total_cost", `{"doubleValue":"Infinity"}`)}, ""},
		{"implausibly large", []string{kv("gen_ai.usage.total_cost", `{"doubleValue":1e12}`)}, ""},
		{"string", []string{kv("gen_ai.usage.total_cost", sv("0.5"))}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := usageSpan(t, append([]string{oneUsage}, tt.attrs...)...)
			if got.ReportedCost != tt.want || got.Tokens.Input != 1 {
				t.Errorf("got cost %q, input %d; want %q, 1", got.ReportedCost, got.Tokens.Input, tt.want)
			}
		})
	}
}

func TestExtractLegacyProviders(t *testing.T) {
	tests := []struct{ system, want string }{
		{"vertex_ai", "gcp.vertex_ai"},
		{"gemini", "gcp.gemini"},
		{"az.ai.inference", "azure.ai.inference"},
		{"az.ai.openai", "azure.ai.openai"},
		{"openai", "openai"},
		{"some.future.provider", "some.future.provider"},
	}
	for _, tt := range tests {
		t.Run(tt.system, func(t *testing.T) {
			got := usageSpan(t, kv("gen_ai.system", sv(tt.system)), kv("gen_ai.usage.input_tokens", iv(1)))
			if got.Provider != tt.want || !got.Deprecated {
				t.Errorf("provider = %q, deprecated = %v; want %q, true", got.Provider, got.Deprecated, tt.want)
			}
		})
	}
}

func TestExtractEnvironment(t *testing.T) {
	tests := []struct {
		name     string
		resource []string
		want     string
	}{
		{"current name", []string{kv("deployment.environment.name", sv("prod"))}, "prod"},
		{"deprecated name", []string{kv("deployment.environment", sv("staging"))}, "staging"},
		{"current name wins", []string{kv("deployment.environment", sv("staging")), kv("deployment.environment.name", sv("prod"))}, "prod"},
		{"neither", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := extract(t, tracesRequest(tt.resource, spanJSON(usageFields, kv("gen_ai.usage.input_tokens", iv(1)))))
			if len(b.Spans) != 1 || b.Spans[0].Resource.Environment != tt.want {
				t.Fatalf("spans = %+v, want one with environment %q", b.Spans, tt.want)
			}
		})
	}
}

func TestExtractTokenValues(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  int64 // -1: the span is invalid
	}{
		{"int as string", `{"intValue":"123"}`, 123},
		{"int as number", `{"intValue":123}`, 123},
		{"whole double", `{"doubleValue":123.0}`, 123},
		{"whole double without fraction", `{"doubleValue":123}`, 123},
		{"negative int", `{"intValue":"-1"}`, -1},
		{"negative double", `{"doubleValue":-5}`, -1},
		{"fractional double", `{"doubleValue":1.5}`, -1},
		{"NaN", `{"doubleValue":"NaN"}`, -1},
		{"infinity", `{"doubleValue":"Infinity"}`, -1},
		{"negative infinity", `{"doubleValue":"-Infinity"}`, -1},
		{"double beyond int64", `{"doubleValue":1e19}`, -1},
		{"string", `{"stringValue":"123"}`, -1},
		{"bool", `{"boolValue":true}`, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := extract(t, tracesRequest(nil, spanJSON(usageFields, kv("gen_ai.usage.input_tokens", tt.value))))
			if len(b.Links) != 1 {
				t.Errorf("links = %d, want 1 whatever the token value", len(b.Links))
			}
			if tt.want < 0 {
				if len(b.Spans) != 0 || b.Stats.InvalidSpans != 1 {
					t.Errorf("got %d spans, %d invalid, want 0 spans, 1 invalid", len(b.Spans), b.Stats.InvalidSpans)
				}
				return
			}
			if len(b.Spans) != 1 || b.Spans[0].Tokens.Input != tt.want || b.Stats.InvalidSpans != 0 {
				t.Errorf("got spans %+v, %d invalid, want one span with %d input tokens", b.Spans, b.Stats.InvalidSpans, tt.want)
			}
		})
	}
}

func TestExtractTimestamp(t *testing.T) {
	start := time.Date(2026, 11, 10, 10, 0, 1, 0, time.UTC)
	tests := []struct {
		name    string
		fields  string
		want    time.Time
		invalid bool
	}{
		{"end time", `"spanId":"` + spanHex + `","startTimeUnixNano":"1794304801000000000","endTimeUnixNano":"` + endNanos + `"`, endTime, false},
		{"start time when end is missing", `"spanId":"` + spanHex + `","startTimeUnixNano":"1794304801000000000"`, start, false},
		{"no timestamp", `"spanId":"` + spanHex + `"`, time.Time{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := extract(t, tracesRequest(nil, spanJSON(tt.fields, kv("gen_ai.usage.input_tokens", iv(1)))))
			if tt.invalid {
				if len(b.Spans) != 0 || b.Stats.InvalidSpans != 1 {
					t.Errorf("got %d spans, %d invalid, want 0 spans, 1 invalid", len(b.Spans), b.Stats.InvalidSpans)
				}
				return
			}
			if len(b.Spans) != 1 || b.Spans[0].End != tt.want {
				t.Errorf("spans = %+v, want one ending at %v", b.Spans, tt.want)
			}
		})
	}
}

func TestExtractLinks(t *testing.T) {
	genAINoUsage := []string{kv("gen_ai.operation.name", sv("chat")), kv("gen_ai.provider.name", sv("anthropic")), kv("error.type", sv("429"))}
	tests := []struct {
		name   string
		fields string
		attrs  []string
		want   []Link
	}{
		{"GenAI span without usage", usageFields, genAINoUsage, []Link{{Trace: traceID, Span: spanID, Parent: rootID}}},
		{"non-GenAI span", usageFields, []string{kv("http.request.method", sv("POST"))}, []Link{{Trace: traceID, Span: spanID, Parent: rootID}}},
		{"root span", `"spanId":"` + rootHex + `","parentSpanId":""`, nil, []Link{{Trace: traceID, Span: rootID}}},
		{"empty span ID", `"spanId":"","parentSpanId":"` + rootHex + `"`, nil, nil},
		{"all-zero span ID", `"spanId":"0000000000000000","parentSpanId":"` + rootHex + `"`, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := extract(t, tracesRequest(nil, spanJSON(tt.fields, tt.attrs...)))
			if len(b.Spans) != 0 || b.Stats.InvalidSpans != 0 {
				t.Errorf("got %d spans, %d invalid, want none", len(b.Spans), b.Stats.InvalidSpans)
			}
			if !slices.Equal(b.Links, tt.want) {
				t.Errorf("links = %v, want %v", b.Links, tt.want)
			}
		})
	}
}

func TestExtractNeverCopiesContent(t *testing.T) {
	quoted := sv(`[{"role":"user","parts":[{"type":"text","content":"` + canary + `"}]}]`)
	span := `{"traceId":"` + traceHex + `","name":"chat ` + canary + `",` + usageFields + `,"attributes":[` + strings.Join([]string{
		kv("gen_ai.provider.name", sv("anthropic")),
		kv("gen_ai.usage.input_tokens", iv(10)),
		kv("gen_ai.input.messages", quoted),
		kv("gen_ai.output.messages", quoted),
		kv("gen_ai.system_instructions", quoted),
		kv("gen_ai.prompt", sv(canary)),
		kv("gen_ai.completion", sv(canary)),
		kv("gen_ai.prompt.0.content", sv(canary)),
	}, ",") + `],` +
		`"events":[{"timeUnixNano":"` + endNanos + `","name":"gen_ai.content.prompt","attributes":[` + kv("gen_ai.prompt", sv(canary)) + `]}],` +
		`"links":[{"traceId":"` + traceHex + `","spanId":"` + rootHex + `","attributes":[` + kv("gen_ai.prompt", sv(canary)) + `]}],` +
		`"status":{"code":2,"message":"` + canary + `"}}`
	b := extract(t, tracesRequest([]string{kv("service.name", sv("svc")), kv("app.note", sv(canary))}, span))

	if len(b.Spans) != 1 {
		t.Fatalf("got %d spans, want 1: the canary span reports usage and must be extracted", len(b.Spans))
	}
	if strings.Contains(fmt.Sprintf("%+v", b), canary) {
		t.Errorf("content reached the batch: %+v", b)
	}
}

func TestExtractStats(t *testing.T) {
	usage := kv("gen_ai.usage.input_tokens", iv(1))
	b := extract(t,
		tracesRequest(nil,
			spanJSON(`"spanId":"1000000000000001"`),
			spanJSON(`"spanId":"1000000000000002","endTimeUnixNano":"`+endNanos+`"`, usage),
			spanJSON(`"spanId":"1000000000000003"`, usage), // no timestamp
		),
		tracesRequest(nil, spanJSON(`"spanId":"1000000000000004","endTimeUnixNano":"`+endNanos+`"`, usage)),
		`{"resourceSpans":[]}`,
	)
	want := Stats{Payloads: 3, SpansSeen: 4, InvalidSpans: 1}
	if b.Stats != want || len(b.Spans) != 2 || len(b.Links) != 4 {
		t.Errorf("stats = %+v, %d spans, %d links; want %+v, 2 spans, 4 links", b.Stats, len(b.Spans), len(b.Links), want)
	}
}

func TestExtractStartTime(t *testing.T) {
	const start = `"startTimeUnixNano":"1794304801000000000"` // 2026-11-10T10:00:01Z
	withStart := extract(t, tracesRequest(nil, spanJSON(usageFields+","+start, oneUsage))).Spans[0]
	if want := time.Date(2026, 11, 10, 10, 0, 1, 0, time.UTC); withStart.Start != want {
		t.Errorf("Start = %v, want %v in UTC", withStart.Start, want)
	}
	if without := usageSpan(t, oneUsage); !without.Start.IsZero() {
		t.Errorf("Start = %v, want zero when the span has no start time", without.Start)
	}
}
