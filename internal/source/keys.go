package source

// The complete allowlist of attribute keys whose values spendd extracts and keeps; in
// particular no gen_ai.*.messages, gen_ai.prompt, gen_ai.completion,
// gen_ai.system_instructions or tool call payloads. The only other reading of attributes
// is hashID in metrics.go: token metric points and their resources are hashed whole
// into an opaque series identity, and nothing but the hash is kept.
const (
	// Resource attributes.
	keyServiceName       = "service.name"
	keyServiceNamespace  = "service.namespace"
	keyK8sNamespace      = "k8s.namespace.name"
	keyEnvironment       = "deployment.environment.name"
	keyEnvironmentLegacy = "deployment.environment" // renamed in semconv 1.27

	// Span and data point attributes.
	keyOperation     = "gen_ai.operation.name"
	keyProvider      = "gen_ai.provider.name"
	keyRequestModel  = "gen_ai.request.model"
	keyResponseModel = "gen_ai.response.model"
	keyResponseID    = "gen_ai.response.id"
	keyTokenType     = "gen_ai.token.type" // only on the deprecated gen_ai.client.token.usage

	keyInputTokens      = "gen_ai.usage.input_tokens"
	keyOutputTokens     = "gen_ai.usage.output_tokens"
	keyCacheReadTokens  = "gen_ai.usage.cache_read.input_tokens"
	keyCacheWriteTokens = "gen_ai.usage.cache_write.input_tokens"
	keyReasoningTokens  = "gen_ai.usage.reasoning.output_tokens"

	// OpenRouter Broadcast's names for the cache counts, read when the names above are absent.
	keyCacheReadTokensOpenRouter  = "gen_ai.usage.input_tokens.cached"
	keyCacheWriteTokensOpenRouter = "gen_ai.usage.input_tokens.cache_write"
	// The part of the cache writes that went to Anthropic's 1-hour cache.
	keyCacheWrite1hTokensOpenRouter = "gen_ai.usage.input_tokens.cache_write_1h"
	// The same count from the Anthropic SDK's built-in tracing.
	keyCacheWrite1hTokensAnthropic = "anthropic.usage.cache_creation.ephemeral_1h_input_tokens"
	// OpenRouter Broadcast's charge for the call, in USD; only used to check spendd's price.
	keyReportedCost = "gen_ai.usage.total_cost"
	// LiteLLM's own price of the call's tokens, in USD; their sum is used the same way. Its
	// totals (original_cost, total_cost) also hold tool and routing fees, discounts and margins.
	keyInputCostLiteLLM  = "gen_ai.cost.input_cost"
	keyOutputCostLiteLLM = "gen_ai.cost.output_cost"

	// Deprecated names, still emitted by older instrumentation.
	keyProviderLegacy         = "gen_ai.system"
	keyInputTokensLegacy      = "gen_ai.usage.prompt_tokens"
	keyOutputTokensLegacy     = "gen_ai.usage.completion_tokens"
	keyCacheWriteTokensLegacy = "gen_ai.usage.cache_creation.input_tokens"

	// OpenLLMetry's names before it moved to the semantic conventions (0.47.5 still sends them).
	keyCacheReadTokensOpenLLMetry  = "gen_ai.usage.cache_read_input_tokens"
	keyCacheWriteTokensOpenLLMetry = "gen_ai.usage.cache_creation_input_tokens"
)

// DeprecatedNames lists the deprecated attribute and metric names spendd still accepts.
var DeprecatedNames = []string{
	keyProviderLegacy,
	keyInputTokensLegacy,
	keyOutputTokensLegacy,
	keyCacheWriteTokensLegacy,
	keyCacheReadTokensOpenLLMetry,
	keyCacheWriteTokensOpenLLMetry,
	keyEnvironmentLegacy,
	MetricTokenUsageLegacy,
}

// MetricTokenUsageLegacy is the deprecated token histogram, replaced by the
// gen_ai.client.inference.usage.* counters.
const MetricTokenUsageLegacy = "gen_ai.client.token.usage"

// legacyProviders maps deprecated gen_ai.system values to gen_ai.provider.name values.
var legacyProviders = map[string]string{
	"vertex_ai":       "gcp.vertex_ai",
	"gemini":          "gcp.gemini",
	"az.ai.inference": "azure.ai.inference",
	"az.ai.openai":    "azure.ai.openai",
}
