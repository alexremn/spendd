// Package source reads OTLP telemetry and extracts the few fields spendd needs.
//
// Privacy invariant: only values of the attribute keys listed in keys.go are extracted
// and kept. Token metric data points are the one exception to "not listed, not read":
// every attribute key and value of the point and its resource is hashed into an opaque
// series identity, and the keys and values themselves are never stored or printed. Span
// attributes outside the allowlist, span events and log records are never read.
package source

import "time"

// Pinned GenAI semantic conventions. Upstream has no tagged release yet, so the pin is a
// commit. Bump all three together.
const (
	SemconvRepository = "https://github.com/open-telemetry/semantic-conventions-genai"
	SemconvRef        = "e6658f14c9d9ea0760825f029cb82e7673f48fab"
	SemconvSchemaURL  = "https://opentelemetry.io/schemas/gen-ai-dev/1.42.0-dev"
)

// Resource holds the resource attributes used for attribution. Nothing else is kept.
type Resource struct {
	ServiceName      string
	ServiceNamespace string
	K8sNamespace     string
	Environment      string
}

// Tokens are counts as reported by instrumentation: per the pinned spec Input includes
// cached tokens and Output includes reasoning tokens.
type Tokens struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	// CacheWrite1h is the part of CacheWrite written to a 1-hour cache.
	CacheWrite1h int64
	Reasoning    int64
}

// Any reports whether at least one count is positive.
func (t Tokens) Any() bool {
	return t.Input > 0 || t.Output > 0 || t.CacheRead > 0 || t.CacheWrite > 0 || t.Reasoning > 0
}

// Link is the identity and parent of a span. Links are kept for every span, GenAI or not,
// so that wrapper detection can walk through unrelated spans in between.
type Link struct {
	Trace  [16]byte
	Span   [8]byte
	Parent [8]byte
}

// Span is a span that reported token usage.
type Span struct {
	Link
	Resource Resource
	// Emitter identifies the instrumentation instance: a hash of the full resource and the
	// instrumentation scope. Usage from one emitter follows one reporting convention.
	Emitter       [16]byte
	Operation     string // gen_ai.operation.name, "" when absent
	Provider      string // gen_ai.provider.name, legacy values normalised
	RequestModel  string
	ResponseModel string
	ResponseID    string
	Start         time.Time // zero when the span has no start time
	End           time.Time
	Tokens        Tokens
	Deprecated    bool   // at least one deprecated attribute name was used
	ReportedCost  string // USD the span says the call cost, as a decimal; "" when absent or unusable
}

// Family is the generation of token metric a point belongs to.
type Family uint8

const (
	// FamilyUsage is gen_ai.client.inference.usage.* (counters) plus the embeddings
	// operation histogram: the current generation.
	FamilyUsage Family = iota + 1
	// FamilyLegacy is the deprecated gen_ai.client.token.usage histogram.
	FamilyLegacy
)

// Kind says which reported total a metric point contributes to.
type Kind uint8

const (
	KindInput  Kind = iota + 1 // includes cached
	KindOutput                 // includes reasoning
	KindCacheRead
	KindCacheWrite
	KindReasoning
)

// Point is one data point of a token metric.
type Point struct {
	Resource      Resource
	Family        Family
	Kind          Kind
	Provider      string
	RequestModel  string
	ResponseModel string
	// Series identifies the time series: metric, full resource, scope and every point
	// attribute, hashed. Points of one series are comparable; nothing else is.
	Series [16]byte
	// Emitter is as on Span. Scope is the instrumentation scope name.
	Emitter    [16]byte
	Scope      string
	Start      time.Time
	Time       time.Time
	Value      float64 // tokens: counter value or histogram sum
	Cumulative bool
	Deprecated bool
	// Embeddings: the embeddings histogram, or a deprecated point of an embeddings
	// operation. Metric families are preferred separately for embeddings and inference.
	Embeddings bool
}

// Stats counts what was read, including what was dropped and why.
type Stats struct {
	Payloads        int // OTLP export requests decoded
	SpansSeen       int
	PointsSeen      int // token metric points seen
	InvalidSpans    int // usage spans dropped: bad token value or no timestamp
	InvalidPoints   int // token metric points dropped: bad value, type or temporality
	LogPayloads     int // log payloads discarded without being decoded
	UnknownPayloads int // JSON objects that are not OTLP export requests
	// RejectedRequests counts otlp-http trace and metric requests that were refused although
	// they may have held usage: the capture was full, the body was too large, unsupported,
	// malformed or unreadable, or the client gave up waiting.
	RejectedRequests int
	// TruncatedRequests counts requests cut off at the end of a file, as when the file is
	// still being written; they were skipped.
	TruncatedRequests int
	// EmptyFiles counts input files (or reads of standard input) that held no OTLP export
	// request; they were skipped.
	EmptyFiles int
}

// Batch is everything extracted from one or more OTLP payloads.
type Batch struct {
	Links  []Link
	Spans  []Span
	Points []Point
	Stats  Stats
}
