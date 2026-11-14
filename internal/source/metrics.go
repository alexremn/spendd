package source

import (
	"cmp"
	"encoding/binary"
	"hash/fnv"
	"slices"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
)

// tokenMetric says what a recognised token metric reports. A zero kind means the kind is
// read from each point's gen_ai.token.type.
type tokenMetric struct {
	family Family
	kind   Kind
}

// tokenMetrics is every metric read. gen_ai.client.inference.operation.* histograms are
// absent on purpose: the spec says they must not be used for totals.
var tokenMetrics = map[string]tokenMetric{
	"gen_ai.client.inference.usage.input_tokens":             {FamilyUsage, KindInput},
	"gen_ai.client.inference.usage.output_tokens":            {FamilyUsage, KindOutput},
	"gen_ai.client.inference.usage.cache_read.input_tokens":  {FamilyUsage, KindCacheRead},
	"gen_ai.client.inference.usage.cache_write.input_tokens": {FamilyUsage, KindCacheWrite},
	"gen_ai.client.inference.usage.reasoning.output_tokens":  {FamilyUsage, KindReasoning},
	metricEmbeddingsInput:                                    {FamilyUsage, KindInput},
	MetricTokenUsageLegacy:                                   {FamilyLegacy, 0},
}

// metricEmbeddingsInput is read because embeddings have no usage counter; the
// histogram's sum is their total.
const metricEmbeddingsInput = "gen_ai.client.embeddings.operation.input_tokens"

// legacyTokenTypes maps gen_ai.token.type values; early instrumentation said "completion".
var legacyTokenTypes = map[string]Kind{"input": KindInput, "output": KindOutput, "completion": KindOutput}

// rawPoint is what spendd uses of a number, histogram or exponential histogram point.
type rawPoint struct {
	attrs       pcommon.Map
	start, time pcommon.Timestamp
	value       float64
	hasValue    bool
}

// MaxPointTokens is the largest value accepted on one metric point: far above any real
// counter, and small enough that float64 still holds whole tokens exactly.
const MaxPointTokens = 1e15

// valid reports whether p can be placed in time and holds a usable token total.
// NaN fails the comparisons.
func (p rawPoint) valid() bool {
	return p.hasValue && p.time != 0 && p.value >= 0 && p.value <= MaxPointTokens
}

// AddMetrics extracts token metric data points from md into b. Points of other metrics
// are skipped without being counted.
func (b *Batch) AddMetrics(md pmetric.Metrics) {
	b.Stats.Payloads++
	rms := md.ResourceMetrics()
	for i := 0; i < rms.Len(); i++ {
		rm := rms.At(i)
		res := resourceOf(rm.Resource().Attributes())
		resID := appendAttrs(nil, rm.Resource().Attributes())
		sms := rm.ScopeMetrics()
		for j := 0; j < sms.Len(); j++ {
			scope := sms.At(j).Scope()
			src := pointSource{
				res:     res,
				resID:   resID,
				scopeID: appendStr(appendStr(nil, scope.Name()), scope.Version()),
				scope:   clip(scope.Name()),
			}
			src.emitter = hashID(src.resID, src.scopeID)
			ms := sms.At(j).Metrics()
			for k := 0; k < ms.Len(); k++ {
				b.addMetric(src, ms.At(k))
			}
		}
	}
}

// pointSource is what every point of one resource and scope has in common.
type pointSource struct {
	res            Resource
	resID, scopeID []byte
	emitter        [16]byte
	scope          string
}

func (b *Batch) addMetric(src pointSource, m pmetric.Metric) {
	tm, known := tokenMetrics[m.Name()]
	if !known {
		return
	}
	points, temporality, usable := dataPoints(m)
	cumulative := temporality == pmetric.AggregationTemporalityCumulative
	usable = usable && (cumulative || temporality == pmetric.AggregationTemporalityDelta)
	metricID := appendStr(appendStr(appendStr(nil, m.Name()), m.Type().String()), temporality.String())

	for _, p := range points {
		b.Stats.PointsSeen++
		if !usable || !p.valid() {
			b.Stats.InvalidPoints++
			continue
		}
		kind := tm.kind
		if tm.family == FamilyLegacy {
			kind = legacyTokenTypes[str(p.attrs, keyTokenType)]
		}
		if kind == 0 {
			b.Stats.InvalidPoints++
			continue
		}
		var start time.Time // zero when the exporter did not say
		if p.start != 0 {
			start = p.start.AsTime().UTC()
		}
		provider, legacyProvider := providerOf(p.attrs)
		b.Points = append(b.Points, Point{
			Resource:      src.res,
			Emitter:       src.emitter,
			Scope:         src.scope,
			Family:        tm.family,
			Kind:          kind,
			Provider:      provider,
			RequestModel:  str(p.attrs, keyRequestModel),
			ResponseModel: str(p.attrs, keyResponseModel),
			Series:        hashID(src.resID, src.scopeID, metricID, appendAttrs(nil, p.attrs)),
			Start:         start,
			Time:          p.time.AsTime().UTC(),
			Value:         p.value,
			Cumulative:    cumulative,
			Deprecated:    tm.family == FamilyLegacy || legacyProvider,
			Embeddings: m.Name() == metricEmbeddingsInput ||
				(tm.family == FamilyLegacy && str(p.attrs, keyOperation) == "embeddings"),
		})
	}
}

// dataPoints flattens m's points. usable is false for instrument types whose values are
// not token totals: gauges, summaries and non-monotonic sums.
func dataPoints(m pmetric.Metric) (pts []rawPoint, temporality pmetric.AggregationTemporality, usable bool) {
	switch m.Type() {
	case pmetric.MetricTypeSum:
		s := m.Sum()
		return numberPoints(s.DataPoints()), s.AggregationTemporality(), s.IsMonotonic()
	case pmetric.MetricTypeHistogram:
		h := m.Histogram()
		return histogramPoints(h.DataPoints().Len(), h.DataPoints().At), h.AggregationTemporality(), true
	case pmetric.MetricTypeExponentialHistogram:
		h := m.ExponentialHistogram()
		return histogramPoints(h.DataPoints().Len(), h.DataPoints().At), h.AggregationTemporality(), true
	case pmetric.MetricTypeGauge:
		// Only counted as seen; never read.
		return make([]rawPoint, m.Gauge().DataPoints().Len()), pmetric.AggregationTemporalityUnspecified, false
	case pmetric.MetricTypeSummary:
		return make([]rawPoint, m.Summary().DataPoints().Len()), pmetric.AggregationTemporalityUnspecified, false
	}
	return nil, pmetric.AggregationTemporalityUnspecified, false
}

func numberPoints(dps pmetric.NumberDataPointSlice) []rawPoint {
	pts := make([]rawPoint, dps.Len())
	for i := range pts {
		dp := dps.At(i)
		pts[i] = rawPoint{attrs: dp.Attributes(), start: dp.StartTimestamp(), time: dp.Timestamp()}
		switch dp.ValueType() {
		case pmetric.NumberDataPointValueTypeInt:
			pts[i].value, pts[i].hasValue = float64(dp.IntValue()), true
		case pmetric.NumberDataPointValueTypeDouble:
			pts[i].value, pts[i].hasValue = dp.DoubleValue(), true
		}
	}
	return pts
}

// histogramPoint is the part shared by histogram and exponential histogram points.
type histogramPoint interface {
	Attributes() pcommon.Map
	StartTimestamp() pcommon.Timestamp
	Timestamp() pcommon.Timestamp
	Sum() float64
	HasSum() bool
}

// histogramPoints reads n points via at; a histogram's sum is the token total.
func histogramPoints[P histogramPoint](n int, at func(int) P) []rawPoint {
	pts := make([]rawPoint, n)
	for i := range pts {
		dp := at(i)
		pts[i] = rawPoint{attrs: dp.Attributes(), start: dp.StartTimestamp(), time: dp.Timestamp(), value: dp.Sum(), hasValue: dp.HasSum()}
	}
	return pts
}

// hashID hashes an identity. A series is its metric, instrument type, temporality, every
// resource attribute, scope and every point attribute; an emitter is the resource and
// scope. All attributes are hashed, not only the allowlisted ones, because two pods of one
// service or two token modalities are different series whose cumulative values must not
// be subtracted from each other. Resource and metric attributes are not prompt content,
// and only the hash is kept.
func hashID(parts ...[]byte) [16]byte {
	h := fnv.New128a()
	for _, p := range parts {
		h.Write(p) // hash writes never fail
	}
	var id [16]byte
	copy(id[:], h.Sum(nil))
	return id
}

// appendStr appends s length-prefixed, so concatenated fields cannot run into each other.
func appendStr(b []byte, s string) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

// appendAttrs appends attrs sorted by key, so the order an exporter wrote them in does
// not change the encoding.
func appendAttrs(b []byte, attrs pcommon.Map) []byte {
	kvs := make([][2]string, 0, attrs.Len())
	for k, v := range attrs.All() {
		kvs = append(kvs, [2]string{k, v.AsString()})
	}
	slices.SortFunc(kvs, func(x, y [2]string) int {
		return cmp.Or(cmp.Compare(x[0], y[0]), cmp.Compare(x[1], y[1]))
	})
	b = binary.AppendUvarint(b, uint64(len(kvs)))
	for _, kv := range kvs {
		b = appendStr(appendStr(b, kv[0]), kv[1])
	}
	return b
}
