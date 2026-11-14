# Builders shared by the fixture generators in this directory (OTLP/JSON as written by the
# Collector file exporter). Each generator includes this module; regenerate a fixture with
#   docker run --rm -v "$PWD":/src -w /src ghcr.io/jqlang/jq:1.8.1 -n -c -f testdata/otlp/<name>.jq > testdata/otlp/<name>.jsonl
# 2026-11-12T00:00:00Z = 1794441600
def day0: 1794441600;
def canary: "CANARY-PROMPT-DO-NOT-LEAK";
def s($k; $v): {key: $k, value: {stringValue: $v}};
def i($k; $v): {key: $k, value: {intValue: ($v | tostring)}};
def nanos($t): $t | tostring + "000000000";
def span($trace; $id; $parent; $name; $end; $attrs):
  {traceId: $trace, spanId: $id, parentSpanId: $parent, name: $name, kind: 3,
   startTimeUnixNano: nanos($end - 1), endTimeUnixNano: nanos($end), attributes: $attrs};
def traces($resource; $spans):
  {resourceSpans: [{resource: {attributes: $resource}, scopeSpans: [{scope: {name: "synthetic"}, spans: $spans}]}]};
# gen_ai attributes of an inference call that got a response.
def chat($provider; $model; $response):
  [s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; $provider),
   s("gen_ai.request.model"; $model), s("gen_ai.response.model"; $model), s("gen_ai.response.id"; $response)];
def usage($in; $out): [i("gen_ai.usage.input_tokens"; $in), i("gen_ai.usage.output_tokens"; $out)];
