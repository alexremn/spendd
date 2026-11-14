package source_test

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/alexremn/spendd/internal/source"
)

const (
	usageMetric = "gen_ai.client.inference.usage."
	unixStart   = "1794308340000000000" // 2026-11-10T10:59:00Z
	unixTime    = "1794308400000000000" // 2026-11-10T11:00:00Z
)

var (
	pointStart = time.Date(2026, 11, 10, 10, 59, 0, 0, time.UTC)
	pointTime  = time.Date(2026, 11, 10, 11, 0, 0, 0, time.UTC)

	podAttrs  = metricAttrs("service.name", "svc", "k8s.namespace.name", "ns", "deployment.environment.name", "prod", "k8s.pod.name", "svc-0")
	chatAttrs = metricAttrs("gen_ai.provider.name", "anthropic", "gen_ai.request.model", "m-req", "gen_ai.response.model", "m-resp", "gen_ai.token.modality", "text")
)

// metricAttrs renders key/value pairs as OTLP JSON string attributes.
func metricAttrs(kv ...string) string {
	parts := make([]string, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, fmt.Sprintf(`{"key":%q,"value":{"stringValue":%q}}`, kv[i], kv[i+1]))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// metricRequest wraps metrics in one export request with one resource and one scope.
func metricRequest(resAttrs string, metrics ...string) []byte {
	return []byte(`{"resourceMetrics":[{"resource":{"attributes":` + resAttrs +
		`},"scopeMetrics":[{"scope":{"name":"test","version":"1.0"},"metrics":[` + strings.Join(metrics, ",") + `]}]}]}`)
}

// metricPoint renders a data point at pointTime; fields is the rest, e.g. `"asInt":"5"`.
func metricPoint(attrs, fields string) string {
	return `{"attributes":` + attrs + `,"startTimeUnixNano":"` + unixStart + `","timeUnixNano":"` + unixTime + `",` + fields + `}`
}

// sumMetric renders a Sum. temporality: 0 unspecified, 1 delta, 2 cumulative.
func sumMetric(name string, temporality int, monotonic bool, points ...string) string {
	return fmt.Sprintf(`{"name":%q,"sum":{"aggregationTemporality":%d,"isMonotonic":%t,"dataPoints":[%s]}}`,
		name, temporality, monotonic, strings.Join(points, ","))
}

// histMetric renders a histogram; typ is "histogram" or "exponentialHistogram".
func histMetric(typ, name string, temporality int, points ...string) string {
	return fmt.Sprintf(`{"name":%q,%q:{"aggregationTemporality":%d,"dataPoints":[%s]}}`,
		name, typ, temporality, strings.Join(points, ","))
}

// legacyHistogram renders the deprecated token histogram with the given gen_ai.token.type.
func legacyHistogram(tokenType string) string {
	attrs := metricAttrs("gen_ai.provider.name", "openai", "gen_ai.token.type", tokenType)
	if tokenType == "" {
		attrs = metricAttrs("gen_ai.provider.name", "openai")
	}
	return histMetric("histogram", source.MetricTokenUsageLegacy, 1, metricPoint(attrs, `"count":"1","sum":42`))
}

func decodeMetrics(t *testing.T, reqs ...[]byte) *source.Batch {
	t.Helper()
	b := &source.Batch{}
	for _, r := range reqs {
		if err := b.AddJSON(r); err != nil {
			t.Fatalf("AddJSON: %v", err)
		}
	}
	return b
}

func onePoint(t *testing.T, b *source.Batch) source.Point {
	t.Helper()
	if len(b.Points) != 1 || b.Stats.PointsSeen != 1 || b.Stats.InvalidPoints != 0 {
		t.Fatalf("points = %d, stats = %+v; want exactly one valid point", len(b.Points), b.Stats)
	}
	return b.Points[0]
}

func TestAddMetricsFamilyAndKind(t *testing.T) {
	counter := func(name string) string { return sumMetric(name, 2, true, metricPoint(chatAttrs, `"asInt":"42"`)) }
	tests := []struct {
		name       string
		metric     string
		family     source.Family
		kind       source.Kind
		deprecated bool
	}{
		{"input counter", counter(usageMetric + "input_tokens"), source.FamilyUsage, source.KindInput, false},
		{"output counter", counter(usageMetric + "output_tokens"), source.FamilyUsage, source.KindOutput, false},
		{"cache read counter", counter(usageMetric + "cache_read.input_tokens"), source.FamilyUsage, source.KindCacheRead, false},
		{"cache write counter", counter(usageMetric + "cache_write.input_tokens"), source.FamilyUsage, source.KindCacheWrite, false},
		{"reasoning counter", counter(usageMetric + "reasoning.output_tokens"), source.FamilyUsage, source.KindReasoning, false},
		{
			"embeddings histogram sum is input",
			histMetric("histogram", "gen_ai.client.embeddings.operation.input_tokens", 1, metricPoint(chatAttrs, `"count":"3","sum":42`)),
			source.FamilyUsage, source.KindInput, false,
		},
		{"deprecated histogram input", legacyHistogram("input"), source.FamilyLegacy, source.KindInput, true},
		{"deprecated histogram output", legacyHistogram("output"), source.FamilyLegacy, source.KindOutput, true},
		{"deprecated histogram completion alias", legacyHistogram("completion"), source.FamilyLegacy, source.KindOutput, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := onePoint(t, decodeMetrics(t, metricRequest(podAttrs, tt.metric)))
			if p.Family != tt.family || p.Kind != tt.kind || p.Deprecated != tt.deprecated || p.Value != 42 {
				t.Errorf("point = family %d kind %d deprecated %t value %v; want %d %d %t 42",
					p.Family, p.Kind, p.Deprecated, p.Value, tt.family, tt.kind, tt.deprecated)
			}
		})
	}
}

func TestAddMetricsEmbeddingsClass(t *testing.T) {
	legacyOp := func(op string) string {
		attrs := metricAttrs("gen_ai.operation.name", op, "gen_ai.token.type", "input")
		return histMetric("histogram", source.MetricTokenUsageLegacy, 1, metricPoint(attrs, `"count":"1","sum":42`))
	}
	tests := []struct {
		name   string
		metric string
		want   bool
	}{
		{"embeddings histogram", histMetric("histogram", "gen_ai.client.embeddings.operation.input_tokens", 1, metricPoint(chatAttrs, `"count":"1","sum":42`)), true},
		{"deprecated histogram of an embeddings operation", legacyOp("embeddings"), true},
		{"deprecated histogram of a chat operation", legacyOp("chat"), false},
		{"deprecated histogram without operation", legacyHistogram("input"), false},
		{"input counter", sumMetric(usageMetric+"input_tokens", 1, true, metricPoint(metricAttrs("gen_ai.operation.name", "embeddings"), `"asInt":"1"`)), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := onePoint(t, decodeMetrics(t, metricRequest(podAttrs, tt.metric))).Embeddings; got != tt.want {
				t.Errorf("Embeddings = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestAddMetricsPointFields(t *testing.T) {
	b := decodeMetrics(t, metricRequest(podAttrs, sumMetric(usageMetric+"input_tokens", 2, true, metricPoint(chatAttrs, `"asInt":"123"`))))
	p := onePoint(t, b)
	if p.Series == ([16]byte{}) || p.Emitter == ([16]byte{}) || p.Series == p.Emitter {
		t.Error("Series and Emitter must both be set, and differ")
	}
	p.Series, p.Emitter = [16]byte{}, [16]byte{}
	want := source.Point{
		Resource: source.Resource{ServiceName: "svc", K8sNamespace: "ns", Environment: "prod"},
		Scope:    "test",
		Family:   source.FamilyUsage, Kind: source.KindInput,
		Provider: "anthropic", RequestModel: "m-req", ResponseModel: "m-resp",
		Start: pointStart, Time: pointTime, Value: 123, Cumulative: true,
	}
	if p != want {
		t.Errorf("point = %+v\nwant    %+v", p, want)
	}
	if b.Stats.Payloads != 1 {
		t.Errorf("payloads = %d, want 1", b.Stats.Payloads)
	}
}

func TestAddMetricsValues(t *testing.T) {
	const name = usageMetric + "output_tokens"
	noStart := `{"attributes":[],"timeUnixNano":"` + unixTime + `","asInt":"9"}`
	tests := []struct {
		name       string
		metric     string
		value      float64
		cumulative bool
		noStart    bool
	}{
		{"int as JSON string", sumMetric(name, 2, true, metricPoint(chatAttrs, `"asInt":"123"`)), 123, true, false},
		{"int as JSON number", sumMetric(name, 2, true, metricPoint(chatAttrs, `"asInt":123`)), 123, true, false},
		{"double", sumMetric(name, 1, true, metricPoint(chatAttrs, `"asDouble":123.5`)), 123.5, false, false},
		{"zero is kept as a cumulative baseline", sumMetric(name, 2, true, metricPoint(chatAttrs, `"asInt":"0"`)), 0, true, false},
		{"delta counter", sumMetric(name, 1, true, metricPoint(chatAttrs, `"asInt":"5"`)), 5, false, false},
		{"histogram sum", histMetric("histogram", name, 2, metricPoint(chatAttrs, `"count":"2","sum":300`)), 300, true, false},
		{"exponential histogram sum", histMetric("exponentialHistogram", name, 1, metricPoint(chatAttrs, `"count":"2","sum":300,"scale":0`)), 300, false, false},
		{"missing start time", sumMetric(name, 1, true, noStart), 9, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := onePoint(t, decodeMetrics(t, metricRequest(podAttrs, tt.metric)))
			if p.Value != tt.value || p.Cumulative != tt.cumulative || !p.Time.Equal(pointTime) {
				t.Errorf("value %v cumulative %t time %v; want %v %t %v", p.Value, p.Cumulative, p.Time, tt.value, tt.cumulative, pointTime)
			}
			if p.Start.IsZero() != tt.noStart {
				t.Errorf("start = %v, want zero: %t", p.Start, tt.noStart)
			}
		})
	}
}

func TestAddMetricsInvalidPoints(t *testing.T) {
	const name = usageMetric + "input_tokens"
	tests := []struct {
		name   string
		metric string
	}{
		{"gauge", `{"name":"` + name + `","gauge":{"dataPoints":[` + metricPoint(chatAttrs, `"asInt":"5"`) + `]}}`},
		{"summary", `{"name":"` + name + `","summary":{"dataPoints":[` + metricPoint(chatAttrs, `"count":"1","sum":5`) + `]}}`},
		{"non-monotonic sum", sumMetric(name, 2, false, metricPoint(chatAttrs, `"asInt":"5"`))},
		{"unspecified temporality", sumMetric(name, 0, true, metricPoint(chatAttrs, `"asInt":"5"`))},
		{"histogram without sum", histMetric("histogram", name, 1, metricPoint(chatAttrs, `"count":"1"`))},
		{"exponential histogram without sum", histMetric("exponentialHistogram", name, 1, metricPoint(chatAttrs, `"count":"1"`))},
		{"no value", sumMetric(name, 1, true, metricPoint(chatAttrs, `"flags":0`))},
		{"zero timestamp", sumMetric(name, 1, true, `{"attributes":[],"startTimeUnixNano":"`+unixStart+`","asInt":"5"}`)},
		{"negative int", sumMetric(name, 1, true, metricPoint(chatAttrs, `"asInt":"-5"`))},
		{"negative double", sumMetric(name, 1, true, metricPoint(chatAttrs, `"asDouble":-0.5`))},
		{"unknown token type", legacyHistogram("cached")},
		{"missing token type", legacyHistogram("")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := decodeMetrics(t, metricRequest(podAttrs, tt.metric))
			if len(b.Points) != 0 || b.Stats.PointsSeen != 1 || b.Stats.InvalidPoints != 1 {
				t.Errorf("points = %d, stats = %+v; want one seen, one invalid, none kept", len(b.Points), b.Stats)
			}
		})
	}
}

// protoMetrics builds a delta output counter with one point and returns it as OTLP
// protobuf and JSON.
func protoMetrics(t *testing.T, fill func(pmetric.NumberDataPoint)) (proto, json []byte) {
	t.Helper()
	md := pmetric.NewMetrics()
	rm := md.ResourceMetrics().AppendEmpty()
	rm.Resource().Attributes().PutStr("service.name", "svc")
	rm.Resource().Attributes().PutStr("k8s.pod.name", "svc-0")
	sm := rm.ScopeMetrics().AppendEmpty()
	sm.Scope().SetName("test")
	m := sm.Metrics().AppendEmpty()
	m.SetName(usageMetric + "output_tokens")
	s := m.SetEmptySum()
	s.SetIsMonotonic(true)
	s.SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	dp := s.DataPoints().AppendEmpty()
	dp.Attributes().PutStr("gen_ai.provider.name", "openai")
	dp.Attributes().PutInt("gen_ai.request.seed", 7) // not allowlisted; only hashed
	dp.SetStartTimestamp(pcommon.NewTimestampFromTime(pointStart))
	dp.SetTimestamp(pcommon.NewTimestampFromTime(pointTime))
	fill(dp)
	proto, err := (&pmetric.ProtoMarshaler{}).MarshalMetrics(md)
	if err != nil {
		t.Fatal(err)
	}
	json, err = (&pmetric.JSONMarshaler{}).MarshalMetrics(md)
	if err != nil {
		t.Fatal(err)
	}
	return proto, json
}

func TestAddMetricsProtoRoundTrip(t *testing.T) {
	proto, json := protoMetrics(t, func(dp pmetric.NumberDataPoint) { dp.SetIntValue(7000) })
	fromProto := &source.Batch{}
	if err := fromProto.AddMetricsProto(proto); err != nil {
		t.Fatal(err)
	}
	p := onePoint(t, fromProto)
	if p.Kind != source.KindOutput || p.Value != 7000 || p.Cumulative || p.Provider != "openai" || !p.Start.Equal(pointStart) {
		t.Errorf("point = %+v", p)
	}
	fromJSON := decodeMetrics(t, json)
	if !reflect.DeepEqual(fromProto.Points, fromJSON.Points) {
		t.Errorf("protobuf and JSON decode differently:\n%+v\n%+v", fromProto.Points, fromJSON.Points)
	}
}

func TestAddMetricsRejectsNonFiniteValues(t *testing.T) {
	tests := []struct {
		name string
		fill func(pmetric.NumberDataPoint)
	}{
		{"NaN", func(dp pmetric.NumberDataPoint) { dp.SetDoubleValue(math.NaN()) }},
		{"+Inf", func(dp pmetric.NumberDataPoint) { dp.SetDoubleValue(math.Inf(1)) }},
		{"-Inf", func(dp pmetric.NumberDataPoint) { dp.SetDoubleValue(math.Inf(-1)) }},
		{"negative int", func(dp pmetric.NumberDataPoint) { dp.SetIntValue(-1) }},
		{"zero timestamp", func(dp pmetric.NumberDataPoint) { dp.SetIntValue(1); dp.SetTimestamp(0) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proto, _ := protoMetrics(t, tt.fill)
			b := &source.Batch{}
			if err := b.AddMetricsProto(proto); err != nil {
				t.Fatal(err)
			}
			if len(b.Points) != 0 || b.Stats.PointsSeen != 1 || b.Stats.InvalidPoints != 1 {
				t.Errorf("points = %d, stats = %+v; want one seen, one invalid, none kept", len(b.Points), b.Stats)
			}
		})
	}
}

func TestAddMetricsIgnoresOtherMetrics(t *testing.T) {
	point := metricPoint(chatAttrs, `"count":"1","sum":5`)
	b := decodeMetrics(t, metricRequest(podAttrs,
		histMetric("histogram", "http.server.request.duration", 2, point),
		histMetric("histogram", "gen_ai.client.inference.operation.duration", 1, point),
		histMetric("histogram", "gen_ai.client.inference.operation.time_to_first_chunk", 1, point),
		`{"name":"process.cpu.utilization","gauge":{"dataPoints":[`+metricPoint("[]", `"asDouble":0.5`)+`]}}`,
	))
	if len(b.Points) != 0 || b.Stats.PointsSeen != 0 || b.Stats.InvalidPoints != 0 || b.Stats.Payloads != 1 {
		t.Errorf("points = %d, stats = %+v; want nothing seen from one payload", len(b.Points), b.Stats)
	}
}

func TestAddMetricsProvider(t *testing.T) {
	tests := []struct {
		name       string
		attrs      string
		want       string
		deprecated bool
	}{
		{"current name", metricAttrs("gen_ai.provider.name", "gcp.vertex_ai"), "gcp.vertex_ai", false},
		{"deprecated name with renamed value", metricAttrs("gen_ai.system", "vertex_ai"), "gcp.vertex_ai", true},
		{"deprecated name with unchanged value", metricAttrs("gen_ai.system", "openai"), "openai", true},
		{"current name wins", metricAttrs("gen_ai.system", "az.ai.openai", "gen_ai.provider.name", "azure.ai.openai"), "azure.ai.openai", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metric := sumMetric(usageMetric+"input_tokens", 1, true, metricPoint(tt.attrs, `"asInt":"1"`))
			p := onePoint(t, decodeMetrics(t, metricRequest(podAttrs, metric)))
			if p.Provider != tt.want || p.Deprecated != tt.deprecated {
				t.Errorf("provider %q deprecated %t; want %q %t", p.Provider, p.Deprecated, tt.want, tt.deprecated)
			}
		})
	}
}

func TestAddMetricsEnvironmentFallback(t *testing.T) {
	tests := []struct {
		name  string
		attrs string
		want  string
	}{
		{"deprecated key", metricAttrs("service.name", "svc", "deployment.environment", "staging"), "staging"},
		{"current key wins", metricAttrs("service.name", "svc", "deployment.environment", "staging", "deployment.environment.name", "prod"), "prod"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metric := sumMetric(usageMetric+"input_tokens", 1, true, metricPoint(chatAttrs, `"asInt":"1"`))
			if got := onePoint(t, decodeMetrics(t, metricRequest(tt.attrs, metric))).Resource.Environment; got != tt.want {
				t.Errorf("environment = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAddMetricsSeries(t *testing.T) {
	series := func(resAttrs, name, pointAttrs string) [16]byte {
		metric := sumMetric(name, 2, true, metricPoint(pointAttrs, `"asInt":"1"`))
		return onePoint(t, decodeMetrics(t, metricRequest(resAttrs, metric))).Series
	}
	const name = usageMetric + "input_tokens"
	base := series(podAttrs, name, chatAttrs)

	tests := []struct {
		name string
		id   [16]byte
		same bool
	}{
		{
			"same attributes in another order",
			series(
				metricAttrs("k8s.pod.name", "svc-0", "deployment.environment.name", "prod", "k8s.namespace.name", "ns", "service.name", "svc"),
				name,
				metricAttrs("gen_ai.token.modality", "text", "gen_ai.response.model", "m-resp", "gen_ai.request.model", "m-req", "gen_ai.provider.name", "anthropic"),
			),
			true,
		},
		{
			"another pod of the same service",
			series(metricAttrs("service.name", "svc", "k8s.namespace.name", "ns", "deployment.environment.name", "prod", "k8s.pod.name", "svc-1"), name, chatAttrs),
			false,
		},
		{
			"another modality",
			series(podAttrs, name, metricAttrs("gen_ai.provider.name", "anthropic", "gen_ai.request.model", "m-req", "gen_ai.response.model", "m-resp", "gen_ai.token.modality", "image")),
			false,
		},
		{"another metric", series(podAttrs, usageMetric+"output_tokens", chatAttrs), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if (tt.id == base) != tt.same {
				t.Errorf("series equal = %t, want %t", tt.id == base, tt.same)
			}
		})
	}
}

func TestAddMetricsEmitter(t *testing.T) {
	point := metricPoint(chatAttrs, `"asInt":"1"`)
	emitter := func(resAttrs string, metric string) [16]byte {
		t.Helper()
		return onePoint(t, decodeMetrics(t, metricRequest(resAttrs, metric))).Emitter
	}
	otherPod := strings.Replace(podAttrs, "svc-0", "svc-1", 1)
	if otherPod == podAttrs {
		t.Fatal("test setup: podAttrs has no pod name to change")
	}
	input := emitter(podAttrs, sumMetric(usageMetric+"input_tokens", 2, true, point))
	if got := emitter(podAttrs, sumMetric(usageMetric+"cache_read.input_tokens", 2, true, point)); got != input {
		t.Error("two metrics of one resource and scope must share an emitter: their totals are split together")
	}
	if got := emitter(podAttrs, sumMetric(usageMetric+"input_tokens", 2, true, metricPoint(metricAttrs("gen_ai.token.modality", "image"), `"asInt":"1"`))); got != input {
		t.Error("point attributes must not change the emitter")
	}
	if got := emitter(otherPod, sumMetric(usageMetric+"input_tokens", 2, true, point)); got == input {
		t.Error("another pod must be another emitter")
	}
}

func TestAddMetricsBoundsValues(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		wantValid bool
	}{
		{"the largest accepted value", `"asDouble":1e15`, true},
		{"above it", `"asDouble":1.0000001e15`, false},
		{"the largest int64", `"asInt":"9223372036854775807"`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := decodeMetrics(t, metricRequest(podAttrs, sumMetric(usageMetric+"input_tokens", 1, true, metricPoint(chatAttrs, tt.value))))
			if valid := len(b.Points) == 1 && b.Stats.InvalidPoints == 0; valid != tt.wantValid {
				t.Errorf("points = %d, invalid = %d, want valid = %t", len(b.Points), b.Stats.InvalidPoints, tt.wantValid)
			}
		})
	}
}
