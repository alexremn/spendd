# agent_parents.jsonl: one agent run that reports usage at every level.
#   invoke_agent                      usage of the whole run (the sum of what is beneath it)
#   ├─ invoke_workflow                usage of its children
#   │  └─ chat                        framework instrumentation, no response ID
#   │     └─ POST                     HTTP client span, not GenAI
#   │        └─ chat                  provider SDK instrumentation: the actual API call
#   ├─ execute_tool                   a tool that used a model itself and reports it; nothing beneath it
#   └─ fetch_response                 re-reads the stored response (spec: SHOULD NOT report usage)
# Expected: within a service the innermost usage span is the call. The SDK chat span is counted
# (13,500 tokens, $0.0157) and so is the tool span, the only record of its 600 tokens — it names
# no model, so they are unpriced, loudly. aggregate_spans 3 (agent, workflow, fetch_response),
# wrapper_spans 1 (framework chat), spans_counted 2.
include "otlp" {search: "./"};

def trace: "4a000000000000000000000000000001";
def id($n): "4a0000000000000\($n)";
def tokens: usage(12000; 1500) + [i("gen_ai.usage.cache_read.input_tokens"; 4000)];
def op($name): [s("gen_ai.operation.name"; $name), s("gen_ai.provider.name"; "openai")];

traces([s("service.name"; "support-agent"), s("k8s.namespace.name"; "support"), s("deployment.environment.name"; "prod")]; [
  span(trace; id(1); ""; "invoke_agent triage"; day0 + 50410;
    op("invoke_agent") + [s("gen_ai.agent.name"; "triage")] + usage(12500; 1600)) + {kind: 1},
  span(trace; id(2); id(1); "invoke_workflow resolve"; day0 + 50409; op("invoke_workflow") + tokens) + {kind: 1},
  span(trace; id(3); id(2); "chat gpt-6.1-terra"; day0 + 50408;
    op("chat") + [s("gen_ai.request.model"; "gpt-6.1-terra")] + tokens) + {kind: 1},
  span(trace; id(4); id(3); "POST"; day0 + 50407; [s("http.request.method"; "POST"), s("server.address"; "api.openai.com")]),
  span(trace; id(5); id(4); "chat gpt-6.1-terra"; day0 + 50406; chat("openai"; "gpt-6.1-terra"; "resp_agent_1") + tokens),
  span(trace; id(6); id(1); "execute_tool lookup_order"; day0 + 50411;
    [s("gen_ai.operation.name"; "execute_tool"), s("gen_ai.tool.name"; "lookup_order")] + usage(500; 100)) + {kind: 1},
  span(trace; id(7); id(1); "fetch_response"; day0 + 50412;
    op("fetch_response") + [s("gen_ai.response.id"; "resp_agent_1"), s("gen_ai.response.model"; "gpt-6.1-terra")] + tokens)
])
