# content_canary.jsonl: prompt and completion content everywhere instrumentation puts it,
# every copy containing CANARY-PROMPT-DO-NOT-LEAK:
#  - current content attributes: gen_ai.input.messages, gen_ai.output.messages,
#    gen_ai.system_instructions, gen_ai.tool.call.arguments / gen_ai.tool.call.result
#  - deprecated gen_ai.prompt / gen_ai.completion, the indexed gen_ai.prompt.0.content form,
#    and span events (gen_ai.content.prompt / gen_ai.content.completion and the
#    inference details event)
#  - a span link attribute, an error status message, a span name and url.query, and a
#    resource attribute outside the allowlist
#  - a logs request whose log record body is the prompt
# Expected: the usage of the two answered chat calls is counted (3,500 tokens, $0.0037),
# log_payloads 1, and the canary appears in no output or error message.
include "otlp" {search: "./"};

def trace: "5a000000000000000000000000000001";
def id($n): "5a0000000000000\($n)";
def messages($role): "[{\"role\":\"\($role)\",\"parts\":[{\"type\":\"text\",\"content\":\"\(canary)\"}]}]";
def resource: [s("service.name"; "chat-assistant"), s("k8s.namespace.name"; "assist"),
               s("deployment.environment.name"; "prod"), s("app.last_prompt"; canary)];

traces(resource; [
  span(trace; id(1); ""; "POST /ask?q=\(canary)"; day0 + 54010;
    [s("http.request.method"; "POST"), s("url.query"; "q=\(canary)")]) + {kind: 2},
  span(trace; id(2); id(1); "chat claude-haiku-5-5"; day0 + 54004;
    chat("anthropic"; "claude-haiku-5-5"; "msg_canary_1") + usage(1000; 200)
    + [s("gen_ai.input.messages"; messages("user")), s("gen_ai.output.messages"; messages("assistant")),
       s("gen_ai.system_instructions"; "[{\"type\":\"text\",\"content\":\"\(canary)\"}]")])
    + {events: [{timeUnixNano: nanos(day0 + 54004), name: "gen_ai.client.inference.operation.details",
                 attributes: [s("gen_ai.input.messages"; messages("user")), s("gen_ai.output.messages"; messages("assistant"))]}],
       links: [{traceId: trace, spanId: id(1), attributes: [s("gen_ai.prompt"; canary)]}]},
  span(trace; id(3); id(1); "chat gpt-6.1-terra"; day0 + 54008;
    chat("openai"; "gpt-6.1-terra"; "chatcmpl-canary-3") + usage(2000; 300)
    + [s("gen_ai.prompt"; canary), s("gen_ai.completion"; canary),
       s("gen_ai.prompt.0.role"; "user"), s("gen_ai.prompt.0.content"; canary), s("gen_ai.completion.0.content"; canary)])
    + {events: [
        {timeUnixNano: nanos(day0 + 54007), name: "gen_ai.content.prompt", attributes: [s("gen_ai.prompt"; canary)]},
        {timeUnixNano: nanos(day0 + 54008), name: "gen_ai.content.completion", attributes: [s("gen_ai.completion"; canary)]}]},
  span(trace; id(4); id(1); "execute_tool search_docs"; day0 + 54009;
    [s("gen_ai.operation.name"; "execute_tool"), s("gen_ai.tool.name"; "search_docs"),
     s("gen_ai.tool.call.arguments"; "{\"query\":\"\(canary)\"}"), s("gen_ai.tool.call.result"; canary)]) + {kind: 1},
  span(trace; id(5); id(1); "chat claude-haiku-5-5"; day0 + 54002;
    [s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "anthropic"), s("gen_ai.request.model"; "claude-haiku-5-5"),
     s("error.type"; "invalid_request_error"), s("gen_ai.input.messages"; messages("user"))])
    + {status: {code: 2, message: "prompt rejected: \(canary)"}}
]),
{resourceLogs: [{resource: {attributes: resource}, scopeLogs: [{scope: {name: "synthetic"}, logRecords: [
  {timeUnixNano: nanos(day0 + 54004), eventName: "gen_ai.user.message", severityNumber: 9,
   body: {stringValue: canary}, attributes: [s("gen_ai.prompt"; canary)], traceId: trace, spanId: id(2)}]}]}]}
