# retry_storm.jsonl: two kinds of "the same thing again".
#  1. Exporter re-delivery: the batch with trace 2a..01 arrives 5 times with identical trace
#     and span IDs (the exporter timed out waiting for an ack and sent it again).
#     Expected: its usage is counted once; counting.duplicate_spans = 4.
#  2. Application retry storm in trace 2a..02: 6 attempts fail (error.type, status ERROR, no
#     usage), then 2 attempts each get a response with its own response ID and report usage
#     (the client timed out on the first answer and asked again; both were billed).
#     Expected: both successful attempts are counted; the failed ones cost nothing.
# Counting: spans_seen 19, usage_spans 3, spans_counted 3. Total $0.053 for 119,000 tokens.
include "otlp" {search: "./"};

def trace1: "2a000000000000000000000000000001";
def trace2: "2a000000000000000000000000000002";
def resource($svc; $ns): [s("service.name"; $svc), s("k8s.namespace.name"; $ns), s("deployment.environment.name"; "prod")];

traces(resource("ingest-worker"; "ingest"); [
  span(trace1; "2a00000000000001"; ""; "process batch"; day0 + 36005; []) + {kind: 1},
  span(trace1; "2a00000000000002"; "2a00000000000001"; "chat claude-haiku-5-5"; day0 + 36004;
    chat("anthropic"; "claude-haiku-5-5"; "msg_batch_1") + usage(100000; 2000))
]) as $batch
| (range(5) | $batch),
  traces(resource("chat-api"; "assist"); [
    span(trace2; "2a00000000000010"; ""; "POST /v1/answer"; day0 + 36120; [s("http.request.method"; "POST")]) + {kind: 2},
    ( range(1; 7) as $n
      | span(trace2; "2a0000000000001\($n)"; "2a00000000000010"; "chat claude-sonnet-5-5"; day0 + 36000 + $n * 10;
          [s("gen_ai.operation.name"; "chat"), s("gen_ai.provider.name"; "anthropic"),
           s("gen_ai.request.model"; "claude-sonnet-5-5"), s("error.type"; "overloaded_error")])
        + {status: {code: 2}} ),
    span(trace2; "2a00000000000017"; "2a00000000000010"; "chat claude-sonnet-5-5"; day0 + 36080;
      chat("anthropic"; "claude-sonnet-5-5"; "msg_storm_7") + usage(8000; 400)),
    span(trace2; "2a00000000000018"; "2a00000000000010"; "chat claude-sonnet-5-5"; day0 + 36110;
      chat("anthropic"; "claude-sonnet-5-5"; "msg_storm_8") + usage(8000; 600))
  ])
