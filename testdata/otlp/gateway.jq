# gateway.jsonl: two applications call models through a shared, instrumented LLM gateway.
#   trace 1   checkout-api  chat   OpenAI-compatible client: provider "openai", no response ID
#             └─ POST              HTTP client span, not GenAI
#                └─ llm-gateway  chat   the real call: provider "anthropic", response ID
#   trace 2   search-api    chat   [10:00:00–10:00:03], response ID msg_gw_2
#   trace 3   llm-gateway   chat   [10:00:01–10:00:02], the same response ID: trace context was
#                                  lost between the application and the gateway
#   metrics   llm-gateway   the gateway's own token counters for both calls
# Expected: two calls, each counted once from the gateway's span — the record closest to the
# provider — and charged to the application that made it: checkout-api 12,000 tokens $0.04,
# search-api 6,000 tokens $0.02; the gateway is charged nothing and its metrics are not counted.
# wrapper_spans 1 (checkout-api's span), downstream_spans 1, duplicate_responses 1.
include "otlp" {search: "./"};

def app($name): [s("service.name"; $name), s("k8s.namespace.name"; "shop"), s("deployment.environment.name"; "prod")];
def gateway: [s("service.name"; "llm-gateway"), s("k8s.namespace.name"; "platform"), s("deployment.environment.name"; "prod")];
def between($span; $start; $end): $span + {startTimeUnixNano: nanos($start), endTimeUnixNano: nanos($end)};
def counter($name; $value):
  {name: ("gen_ai.client.inference.usage." + $name),
   sum: {aggregationTemporality: 1, isMonotonic: true, dataPoints: [{
     startTimeUnixNano: nanos(day0 + 36000), timeUnixNano: nanos(day0 + 36060), asInt: ($value | tostring),
     attributes: [s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "anthropic"),
                  s("gen_ai.request.model"; "claude-sonnet-5-5"), s("gen_ai.response.model"; "claude-sonnet-5-5"),
                  s("gen_ai.token.modality"; "text")]}]}};

traces(app("checkout-api"); [
  span("5a000000000000000000000000000001"; "5a00000000000001"; ""; "chat claude-sonnet-5-5"; day0 + 36003;
    [s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "openai"), s("gen_ai.request.model"; "claude-sonnet-5-5")]
    + usage(10000; 2000)),
  span("5a000000000000000000000000000001"; "5a00000000000002"; "5a00000000000001"; "POST"; day0 + 36003;
    [s("http.request.method"; "POST"), s("server.address"; "llm-gateway.platform.svc")])
]),
traces(gateway; [
  span("5a000000000000000000000000000001"; "5a00000000000003"; "5a00000000000002"; "chat claude-sonnet-5-5"; day0 + 36002;
    chat("anthropic"; "claude-sonnet-5-5"; "msg_gw_1") + usage(10000; 2000))
]),
traces(app("search-api"); [
  between(span("5b000000000000000000000000000001"; "5b00000000000001"; ""; "chat claude-sonnet-5-5"; 0;
    chat("anthropic"; "claude-sonnet-5-5"; "msg_gw_2") + usage(5000; 1000)); day0 + 36010; day0 + 36013)
]),
traces(gateway; [
  between(span("5c000000000000000000000000000001"; "5c00000000000001"; ""; "chat claude-sonnet-5-5"; 0;
    chat("anthropic"; "claude-sonnet-5-5"; "msg_gw_2") + usage(5000; 1000)); day0 + 36011; day0 + 36012)
]),
{resourceMetrics: [{resource: {attributes: gateway},
  scopeMetrics: [{scope: {name: "synthetic"}, metrics: [counter("input_tokens"; 15000), counter("output_tokens"; 3000)]}]}]}
