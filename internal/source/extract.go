package source

import (
	"math"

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
		sss := rs.ScopeSpans()
		for j := 0; j < sss.Len(); j++ {
			spans := sss.At(j).Spans()
			for k := 0; k < spans.Len(); k++ {
				b.addSpan(res, spans.At(k))
			}
		}
	}
}

func (b *Batch) addSpan(res Resource, sp ptrace.Span) {
	b.Stats.SpansSeen++
	link := Link{Trace: sp.TraceID(), Span: sp.SpanID(), Parent: sp.ParentSpanID()}
	if link.Span != ([8]byte{}) {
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
	if end == 0 {
		// Without a timestamp the usage cannot be placed on a day or priced by date.
		b.Stats.InvalidSpans++
		return
	}

	provider, legacyProvider := providerOf(attrs)
	b.Spans = append(b.Spans, Span{
		Link:          link,
		Resource:      res,
		Operation:     str(attrs, keyOperation),
		Provider:      provider,
		RequestModel:  str(attrs, keyRequestModel),
		ResponseModel: str(attrs, keyResponseModel),
		ResponseID:    str(attrs, keyResponseID),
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
	read := func(current, legacy string) int64 {
		v, present, valid := count(attrs, current)
		if !present && legacy != "" {
			v, present, valid = count(attrs, legacy)
			deprecated = deprecated || present
		}
		if present && !valid {
			ok = false
		}
		return v
	}
	t.Input = read(keyInputTokens, keyInputTokensLegacy)
	t.Output = read(keyOutputTokens, keyOutputTokensLegacy)
	t.CacheRead = read(keyCacheReadTokens, "")
	t.CacheWrite = read(keyCacheWriteTokens, keyCacheWriteTokensLegacy)
	t.Reasoning = read(keyReasoningTokens, "")
	return t, deprecated, ok
}

// count reads a token count attribute. valid is false for negative, fractional or
// non-numeric values.
func count(attrs pcommon.Map, key string) (n int64, present, valid bool) {
	v, found := attrs.Get(key)
	if !found {
		return 0, false, true
	}
	switch v.Type() {
	case pcommon.ValueTypeInt:
		n = v.Int()
		return n, true, n >= 0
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
	if math.IsNaN(f) || f < 0 || f >= math.MaxInt64 || f != math.Trunc(f) {
		return 0, false
	}
	return int64(f), true
}

func str(attrs pcommon.Map, key string) string {
	v, ok := attrs.Get(key)
	if !ok || v.Type() != pcommon.ValueTypeStr {
		return ""
	}
	return v.Str()
}
