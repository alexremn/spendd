# new_names.jsonl / old_names.jsonl: the same usage written with the current attribute names
# and with the deprecated names older instrumentation still emits (run through Docker as
# shown in otlp.jq):
#   jq -n -c --arg names new -f testdata/otlp/names.jq > testdata/otlp/new_names.jsonl
#   jq -n -c --arg names old -f testdata/otlp/names.jq > testdata/otlp/old_names.jsonl
# old uses gen_ai.system, gen_ai.usage.prompt_tokens, gen_ai.usage.completion_tokens,
# gen_ai.usage.cache_creation.input_tokens and deployment.environment. cache_read and
# reasoning have no deprecated names, so they stay current. The third call carries both
# generations, with decoy values in the deprecated names: the current names must win.
# Expected: identical cost rows for both files; only counting.deprecated_spans differs
# (2 for old, 0 for new). Total $0.2085 for 93,500 tokens.
include "otlp" {search: "./"};

def legacy: {
  "gen_ai.provider.name": "gen_ai.system",
  "gen_ai.usage.input_tokens": "gen_ai.usage.prompt_tokens",
  "gen_ai.usage.output_tokens": "gen_ai.usage.completion_tokens",
  "gen_ai.usage.cache_write.input_tokens": "gen_ai.usage.cache_creation.input_tokens",
  "deployment.environment.name": "deployment.environment"
};
def named: if $names == "old" then map(.key |= (legacy[.] // .)) else . end;
def decoys:
  if $names == "old"
  then [s("gen_ai.system"; "az.ai.openai"), i("gen_ai.usage.prompt_tokens"; 1), i("gen_ai.usage.completion_tokens"; 1)]
  else [] end;

if ($names | IN("new", "old")) then . else error("--arg names must be new or old") end
| traces([s("service.name"; "assistant-api"), s("k8s.namespace.name"; "assist"), s("deployment.environment.name"; "prod")] | named; [
    span("1a000000000000000000000000000001"; "1a00000000000001"; ""; "chat claude-sonnet-5-5"; day0 + 32400;
      chat("anthropic"; "claude-sonnet-5-5"; "msg_names_1") + usage(50000; 6000)
      + [i("gen_ai.usage.cache_read.input_tokens"; 20000), i("gen_ai.usage.cache_write.input_tokens"; 5000),
         i("gen_ai.usage.reasoning.output_tokens"; 2000)] | named),
    span("1a000000000000000000000000000002"; "1a00000000000002"; ""; "chat gpt-6.1-sol"; day0 + 32460;
      chat("openai"; "gpt-6.1-sol"; "chatcmpl-names-2") + usage(30000; 3000)
      + [i("gen_ai.usage.cache_read.input_tokens"; 10000), i("gen_ai.usage.reasoning.output_tokens"; 1000)] | named),
    span("1a000000000000000000000000000003"; "1a00000000000003"; ""; "chat gpt-6.1-sol"; day0 + 32520;
      chat("openai"; "gpt-6.1-sol"; "chatcmpl-names-3") + usage(4000; 500) + decoys)
  ])
