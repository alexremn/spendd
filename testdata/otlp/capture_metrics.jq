# capture_metrics.jsonl: metrics for `make example-check`. Two callers of one gateway are told apart
# only by a private attribute, and two instances only by a private resource attribute, so a capture
# that drops those attributes miscounts; one that keeps their values leaks the canary. The second
# request has more points than the first. Expected: 1,000 input tokens for metered-gateway.
# The third request must not be captured at all: an unlisted service and a metric of another kind.
include "otlp" {search: "./"};

def point($caller; $time; $value):
  {attributes: [s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "anthropic"),
                s("gen_ai.request.model"; "claude-sonnet-5-5"), s("gen_ai.token.type"; "input"),
                s("metadata.requester_ip_address"; canary + $caller)],
   startTimeUnixNano: nanos(day0), timeUnixNano: nanos(day0 + $time), count: "1", sum: $value, bucketCounts: ["1"],
   exemplars: [{timeUnixNano: nanos(day0 + $time), asDouble: $value, filteredAttributes: [s("gen_ai.input.messages"; canary)]}]};
def rm($service; $instance; $name; $points):
  {resource: {attributes: [s("service.name"; $service), s("deployment.environment.name"; "prod"), s("custom.instance"; canary + $instance)]},
   scopeMetrics: [{scope: {name: "synthetic", attributes: [s("custom.scope"; canary)]}, metrics: [
     {name: $name, description: canary, unit: "{token}", histogram: {aggregationTemporality: 2, dataPoints: $points}}]}]};
def tokens: "gen_ai.client.token.usage";

{resourceMetrics: [
  rm("metered-gateway"; "a"; tokens; [point("1"; 60; 100)]),
  rm("metered-gateway"; "b"; tokens; [point("1"; 60; 200)])]},
{resourceMetrics: [
  rm("metered-gateway"; "a"; tokens; [point("1"; 120; 150), point("2"; 120; 250)]),
  rm("metered-gateway"; "b"; tokens; [point("1"; 120; 600)])]},
{resourceMetrics: [
  rm("NOT-CAPTURED-service"; "a"; tokens; [point("1"; 60; 1)]),
  rm("metered-gateway"; "a"; "NOT-CAPTURED.duration"; [point("1"; 60; 1)])]}
