package source

import (
	"math"
	"strconv"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// AddTraces extracts span links and token usage from td into b.
func (b *Batch) AddTraces(td ptrace.Traces) {
	b.Stats.Payloads++
	rss := td.ResourceSpans()
	for i := 0; i < rss.Len(); i++ {
		rs := rss.At(i)
		res := resourceOf(rs.Resource().Attributes())
		resID := appendAttrs(nil, rs.Resource().Attributes())
		sss := rs.ScopeSpans()
		for j := 0; j < sss.Len(); j++ {
			scope := sss.At(j).Scope()
			emitter := hashID(resID, appendStr(appendStr(nil, scope.Name()), scope.Version()))
			spans := sss.At(j).Spans()
			for k := 0; k < spans.Len(); k++ {
				b.addSpan(res, emitter, spans.At(k))
			}
		}
	}
}

func (b *Batch) addSpan(res Resource, emitter [16]byte, sp ptrace.Span) {
	b.Stats.SpansSeen++
	link := Link{Trace: sp.TraceID(), Span: sp.SpanID(), Parent: sp.ParentSpanID()}
	hasID := link.Span != ([8]byte{})
	if hasID {
		b.Links = append(b.Links, link)
	}

	attrs := sp.Attributes()
	tokens, deprecated, ok := tokensOf(attrs)
	if !ok {
		b.Stats.InvalidSpans++
		return
	}
	if !tokens.Any() {
		return
	}
	end := sp.EndTimestamp()
	if end == 0 {
		end = sp.StartTimestamp()
	}
	// Without a timestamp the usage cannot be placed on a day or priced by date. Without
	// a span ID (invalid in OTLP) a re-delivered copy could not be recognised.
	if end == 0 || !hasID {
		b.Stats.InvalidSpans++
		return
	}

	var start time.Time
	if ts := sp.StartTimestamp(); ts != 0 {
		start = ts.AsTime().UTC()
	}
	provider, legacyProvider := providerOf(attrs)
	b.Spans = append(b.Spans, Span{
		Link:          link,
		Resource:      res,
		Emitter:       emitter,
		Operation:     str(attrs, keyOperation),
		Provider:      provider,
		RequestModel:  str(attrs, keyRequestModel),
		ResponseModel: str(attrs, keyResponseModel),
		ResponseID:    str(attrs, keyResponseID),
		ReportedCost:  reportedCost(attrs),
		Start:         start,
		End:           end.AsTime().UTC(),
		Tokens:        tokens,
		Deprecated:    deprecated || legacyProvider,
	})
}

func resourceOf(attrs pcommon.Map) Resource {
	env := str(attrs, keyEnvironment)
	if env == "" {
		env = str(attrs, keyEnvironmentLegacy)
	}
	return Resource{
		ServiceName:      str(attrs, keyServiceName),
		ServiceNamespace: str(attrs, keyServiceNamespace),
		K8sNamespace:     str(attrs, keyK8sNamespace),
		Environment:      env,
	}
}

// providerOf returns the provider and whether it came from the deprecated gen_ai.system.
func providerOf(attrs pcommon.Map) (string, bool) {
	if p := str(attrs, keyProvider); p != "" {
		return p, false
	}
	p := str(attrs, keyProviderLegacy)
	if renamed, ok := legacyProviders[p]; ok {
		p = renamed
	}
	return p, p != ""
}

// tokensOf reads the usage attributes. Current names win over deprecated ones. ok is false
// when a present attribute is not a non-negative whole number.
func tokensOf(attrs pcommon.Map) (t Tokens, deprecated, ok bool) {
	ok = true
	read := func(current string, legacy ...string) int64 {
		v, present, valid := count(attrs, current)
		for _, name := range legacy {
			if present {
				break
			}
			v, present, valid = count(attrs, name)
			deprecated = deprecated || present
		}
		if present && !valid {
			ok = false
		}
		return v
	}
	t.Input = read(keyInputTokens, keyInputTokensLegacy)
	t.Output = read(keyOutputTokens, keyOutputTokensLegacy)
	// or picks a vendor's name when the first one is absent; it is not deprecated.
	or := func(first, vendor string) string {
		if _, found := attrs.Get(first); found {
			return first
		}
		return vendor
	}
	t.CacheRead = read(or(keyCacheReadTokens, keyCacheReadTokensOpenRouter), keyCacheReadTokensOpenLLMetry)
	t.CacheWrite = read(or(keyCacheWriteTokens, keyCacheWriteTokensOpenRouter), keyCacheWriteTokensLegacy, keyCacheWriteTokensOpenLLMetry)
	t.CacheWrite1h = read(or(keyCacheWrite1hTokensOpenRouter, keyCacheWrite1hTokensAnthropic))
	// 1-hour writes are cache writes, also where the total is missing or says fewer.
	t.CacheWrite = max(t.CacheWrite, t.CacheWrite1h)
	t.Reasoning = read(keyReasoningTokens)
	return t, deprecated, ok
}

// reportedCost reads the cost a span reports for its call, as the shortest decimal that
// reads back as the same number. An unusable value only leaves the call out of the cost
// check, so it is dropped rather than making the span invalid.
func reportedCost(attrs pcommon.Map) string {
	f, ok := cost(attrs, keyReportedCost)
	if _, found := attrs.Get(keyReportedCost); !found {
		in, okIn := cost(attrs, keyInputCostLiteLLM)
		out, okOut := cost(attrs, keyOutputCostLiteLLM)
		f, ok = in+out, okIn && okOut
	}
	if !ok {
		return ""
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// cost reads a cost attribute in USD; false when it is absent or no plausible cost.
func cost(attrs pcommon.Map, key string) (float64, bool) {
	v, found := attrs.Get(key)
	if !found {
		return 0, false
	}
	var f float64
	switch v.Type() {
	case pcommon.ValueTypeDouble:
		f = v.Double()
	case pcommon.ValueTypeInt:
		f = float64(v.Int())
	default:
		return 0, false
	}
	return f, f >= 0 && f <= maxReportedCost // false for NaN too
}

// Bounds on what one record may claim. Telemetry is untrusted: a single absurd value must
// not be able to dominate, overflow or bloat a result.
const (
	// MaxSpanTokens is the largest token count accepted on one span. No call or agent run
	// uses a trillion tokens; larger values are corrupt.
	MaxSpanTokens = 1_000_000_000_000
	// maxValueBytes caps every string kept from telemetry (names, models, IDs).
	maxValueBytes = 256
	// maxReportedCost is the largest cost in USD accepted for one call; larger values are corrupt.
	maxReportedCost = 1_000_000
)

// count reads a token count attribute. valid is false for negative, fractional,
// non-numeric or implausibly large values.
func count(attrs pcommon.Map, key string) (n int64, present, valid bool) {
	v, found := attrs.Get(key)
	if !found {
		return 0, false, true
	}
	switch v.Type() {
	case pcommon.ValueTypeInt:
		n = v.Int()
		return n, true, n >= 0 && n <= MaxSpanTokens
	case pcommon.ValueTypeDouble:
		n, valid = wholeTokens(v.Double())
		return n, true, valid
	default:
		return 0, true, false
	}
}

// wholeTokens converts a float token count, rejecting negative, fractional, NaN and
// out-of-range values.
func wholeTokens(f float64) (int64, bool) {
	if math.IsNaN(f) || f < 0 || f > MaxSpanTokens || f != math.Trunc(f) {
		return 0, false
	}
	return int64(f), true
}

// str returns a string attribute, clipped to maxValueBytes.
func str(attrs pcommon.Map, key string) string {
	v, ok := attrs.Get(key)
	if !ok || v.Type() != pcommon.ValueTypeStr {
		return ""
	}
	return clip(v.Str())
}

// clip shortens s to maxValueBytes on a rune boundary and marks the cut, so an oversized
// value stays recognisable as one.
func clip(s string) string {
	if len(s) <= maxValueBytes {
		return s
	}
	const mark = "…(truncated)"
	cut := maxValueBytes - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}
