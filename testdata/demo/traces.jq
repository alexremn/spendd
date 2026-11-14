# Builds the synthetic demo traces. Run: jq -n -c -f gen_demo.jq
def s($k; $v): {key: $k, value: {stringValue: $v}};
def i($k; $v): {key: $k, value: {intValue: ($v|tostring)}};
def res($svc; $ns; $envkey): {attributes: [s("service.name"; $svc), s("k8s.namespace.name"; $ns), s($envkey; "prod"), s("k8s.pod.name"; $svc + "-7d9f")]};
def span($trace; $id; $parent; $name; $kind; $end; $attrs):
  {traceId: $trace, spanId: $id, parentSpanId: $parent, name: $name, kind: $kind,
   startTimeUnixNano: (($end - 2) | tostring + "000000000"),
   endTimeUnixNano: ($end | tostring + "000000000"), attributes: $attrs};
def req($res; $spans): {resourceSpans: [{resource: $res, scopeSpans: [{scope: {name: "synthetic"}, spans: $spans}]}]};
def canary: "CANARY-PROMPT-DO-NOT-LEAK";

# 2026-11-10T10:00:00Z = 1794304800 ; 2026-11-11T09:00:00Z = 1794387600
( req(res("checkout-api"; "payments"; "deployment.environment.name"); [
    span("0a000000000000000000000000000001"; "1000000000000001"; ""; "POST /checkout"; 2; 1794304805; [s("http.request.method"; "POST")]),
    (span("0a000000000000000000000000000001"; "1000000000000002"; "1000000000000001"; "chat claude-sonnet-5-5"; 3; 1794304803; [
       s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "anthropic"),
       s("gen_ai.request.model"; "claude-sonnet-5-5"), s("gen_ai.response.model"; "claude-sonnet-5-5"),
       s("gen_ai.response.id"; "msg_01A"),
       i("gen_ai.usage.input_tokens"; 120000), i("gen_ai.usage.output_tokens"; 9000),
       i("gen_ai.usage.cache_read.input_tokens"; 80000), i("gen_ai.usage.cache_write.input_tokens"; 10000),
       i("gen_ai.usage.reasoning.output_tokens"; 3000),
       s("gen_ai.input.messages"; "[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"" + canary + "\"}]}]")])
     + {events: [{timeUnixNano: "1794304802000000000", name: "gen_ai.content.prompt", attributes: [s("gen_ai.prompt"; canary)]}]}),
    span("0a000000000000000000000000000001"; "1000000000000003"; "1000000000000001"; "chat claude-sonnet-5-5"; 3; 1794304804; [
       s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "anthropic"),
       s("gen_ai.request.model"; "claude-sonnet-5-5"), s("gen_ai.response.model"; "claude-sonnet-5-5"),
       s("gen_ai.response.id"; "msg_01B"),
       i("gen_ai.usage.input_tokens"; 30000), i("gen_ai.usage.output_tokens"; 5000)])
  ]) ) as $first
| $first, $first,   # the exporter timed out and sent the same batch again
  req(res("checkout-api"; "payments"; "deployment.environment.name"); [
    span("0a000000000000000000000000000002"; "1000000000000011"; ""; "POST /checkout"; 2; 1794305400; [s("http.request.method"; "POST")]),
    # application retry storm: three rate-limited attempts report no usage, the fourth succeeds
    ( ("1000000000000012", "1000000000000013", "1000000000000014") as $id
      | span("0a000000000000000000000000000002"; $id; "1000000000000011"; "chat claude-sonnet-5-5"; 3; 1794305390; [
          s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "anthropic"),
          s("gen_ai.request.model"; "claude-sonnet-5-5"), s("error.type"; "429")])
        + {status: {code: 2}} ),
    span("0a000000000000000000000000000002"; "1000000000000015"; "1000000000000011"; "chat claude-sonnet-5-5"; 3; 1794305399; [
       s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "anthropic"),
       s("gen_ai.request.model"; "claude-sonnet-5-5"), s("gen_ai.response.model"; "claude-sonnet-5-5"),
       s("gen_ai.response.id"; "msg_01C"),
       i("gen_ai.usage.input_tokens"; 20000), i("gen_ai.usage.output_tokens"; 4000)])
  ]),
  req(res("support-bot"; "support"; "deployment.environment.name"); [
    # agent parent: cumulative usage of its children, must not be counted
    span("0b000000000000000000000000000001"; "2000000000000021"; ""; "invoke_agent support-triage"; 1; 1794308410; [
       s("gen_ai.operation.name"; "invoke_agent"), s("gen_ai.provider.name"; "openai"), s("gen_ai.agent.name"; "support-triage"),
       i("gen_ai.usage.input_tokens"; 60000), i("gen_ai.usage.output_tokens"; 7000)]),
    # framework span wrapping the SDK span below, with an HTTP span in between
    span("0b000000000000000000000000000001"; "2000000000000022"; "2000000000000021"; "chat gpt-6.1-sol"; 1; 1794308404; [
       s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "openai"), s("gen_ai.request.model"; "gpt-6.1-sol"),
       i("gen_ai.usage.input_tokens"; 25000), i("gen_ai.usage.output_tokens"; 3000), i("gen_ai.usage.cache_read.input_tokens"; 10000)]),
    span("0b000000000000000000000000000001"; "2000000000000023"; "2000000000000022"; "POST"; 3; 1794308404; [s("http.request.method"; "POST")]),
    span("0b000000000000000000000000000001"; "2000000000000024"; "2000000000000023"; "chat gpt-6.1-sol"; 3; 1794308403; [
       s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "openai"),
       s("gen_ai.request.model"; "gpt-6.1-sol"), s("gen_ai.response.model"; "gpt-6.1-sol"), s("gen_ai.response.id"; "chatcmpl-1"),
       i("gen_ai.usage.input_tokens"; 25000), i("gen_ai.usage.output_tokens"; 3000), i("gen_ai.usage.cache_read.input_tokens"; 10000)]),
    span("0b000000000000000000000000000001"; "2000000000000025"; "2000000000000021"; "execute_tool lookup_order"; 1; 1794308405; [
       s("gen_ai.operation.name"; "execute_tool"), s("gen_ai.tool.name"; "lookup_order")]),
    span("0b000000000000000000000000000001"; "2000000000000026"; "2000000000000021"; "chat gpt-6.1-sol"; 3; 1794308409; [
       s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "openai"),
       s("gen_ai.request.model"; "gpt-6.1-sol"), s("gen_ai.response.model"; "gpt-6.1-sol"), s("gen_ai.response.id"; "chatcmpl-2"),
       i("gen_ai.usage.input_tokens"; 35000), i("gen_ai.usage.output_tokens"; 4000), i("gen_ai.usage.reasoning.output_tokens"; 1500)])
  ]),
  # older instrumentation: deprecated attribute names, dated model snapshot, next day
  req(res("search-ranker"; "search"; "deployment.environment"); [
    span("0c000000000000000000000000000001"; "3000000000000031"; ""; "openai.chat"; 3; 1794387600; [
       s("gen_ai.system"; "openai"), s("llm.request.type"; "chat"),
       s("gen_ai.request.model"; "gpt-4o-mini"), s("gen_ai.response.model"; "gpt-4o-mini-2024-07-18"),
       i("gen_ai.usage.prompt_tokens"; 500000), i("gen_ai.usage.completion_tokens"; 80000),
       s("gen_ai.prompt.0.content"; canary)])
  ]),
  # a model that is not in the price table
  req({attributes: [s("service.name"; "lab-notebook"), s("k8s.namespace.name"; "sandbox")]}; [
    span("0d000000000000000000000000000001"; "4000000000000041"; ""; "chat llama-3.3-70b-versatile"; 3; 1794391200; [
       s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "groq"),
       s("gen_ai.request.model"; "llama-3.3-70b-versatile"),
       i("gen_ai.usage.input_tokens"; 400000), i("gen_ai.usage.output_tokens"; 60000)])
  ])
