# Builds the synthetic demo metrics. Run: jq -n -c -f testdata/demo/metrics.jq > testdata/demo/metrics.jsonl
def s($k; $v): {key: $k, value: {stringValue: $v}};
def res($svc; $ns; $pod): {attributes: [s("service.name"; $svc), s("k8s.namespace.name"; $ns), s("deployment.environment.name"; "prod"), s("k8s.pod.name"; $pod)]};
def nanos($t): $t | tostring + "000000000";
# a monotonic token counter with one data point; temporality 1 = delta, 2 = cumulative
def counter($name; $temporality; $model; $start; $time; $value):
  {name: ("gen_ai.client.inference.usage." + $name), unit: "{token}",
   sum: {aggregationTemporality: $temporality, isMonotonic: true, dataPoints: [{
     attributes: [s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "anthropic"),
                  s("gen_ai.request.model"; $model), s("gen_ai.response.model"; $model), s("gen_ai.token.modality"; "text")],
     startTimeUnixNano: nanos($start), timeUnixNano: nanos($time), asInt: ($value | tostring)}]}};
def rm($res; $metrics): {resource: $res, scopeMetrics: [{scope: {name: "synthetic"}, metrics: $metrics}]};

# support-digest emits no spans, only cumulative counters started at
# 2026-11-10T10:59:00Z = 1794308340 and exported every minute from 11:00:00Z = 1794308400.
def digest($time; $input; $output; $cacheRead):
  rm(res("support-digest"; "support"; "support-digest-0"); [
    counter("input_tokens"; 2; "claude-haiku-5-5"; 1794308340; $time; $input),
    counter("output_tokens"; 2; "claude-haiku-5-5"; 1794308340; $time; $output),
    counter("cache_read.input_tokens"; 2; "claude-haiku-5-5"; 1794308340; $time; $cacheRead)]);

{resourceMetrics: [
  digest(1794308400; 100000; 10000; 0),
  # checkout-api also has spans in traces.jsonl, so --count-from auto must ignore this
  # delta counter (10:04:00Z..10:05:00Z) or its tokens would be counted twice
  rm(res("checkout-api"; "payments"; "checkout-api-7d9f"); [
    counter("input_tokens"; 1; "claude-sonnet-5-5"; 1794305040; 1794305100; 170000)])]},
{resourceMetrics: [digest(1794308460; 250000; 25000; 50000)]},
{resourceMetrics: [digest(1794308520; 400000; 40000; 150000)]}
