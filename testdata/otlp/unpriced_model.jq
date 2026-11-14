# unpriced_model.jsonl: one call to a model in the price table, one to a model that is not.
# Expected: the unknown model's rows have cost_usd null and unpriced true, a loud
# "UNPRICED mistral_ai/mistral-large-3" warning is raised, and the total is the cost of the
# known model only ($0.025; 320,000 tokens unpriced). The unknown model never costs zero.
include "otlp" {search: "./"};

traces([s("service.name"; "eval-runner"), s("k8s.namespace.name"; "research"), s("deployment.environment.name"; "staging")]; [
  span("3a000000000000000000000000000001"; "3a00000000000001"; ""; "chat claude-haiku-5-5"; day0 + 43200;
    chat("anthropic"; "claude-haiku-5-5"; "msg_eval_1") + usage(200000; 10000)),
  span("3a000000000000000000000000000002"; "3a00000000000002"; ""; "chat mistral-large-3"; day0 + 43260;
    chat("mistral_ai"; "mistral-large-3"; "cmpl-eval-2") + usage(300000; 20000))
])
