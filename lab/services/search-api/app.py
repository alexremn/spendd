"""search-api: anthropic 2.8.0 calling through llm-gateway; the SDK's traceparent lets the gateway join the trace."""

import os

from common import telemetry  # noqa: F401  first: privacy flags and providers before the SDK loads

import anthropic  # noqa: E402

from common import prompts, shell  # noqa: E402

GATEWAY_URL = os.environ["LAB_GATEWAY_URL"]
GATEWAY_KEY = os.environ["LAB_GATEWAY_KEY"]


# Above the gateway's 120 s request timeout, so a slow call fails in the gateway, which counts it, not here first.
CLIENT = {**shell.ONE_ATTEMPT, "timeout": 130}


# The provider key stays in the gateway: SPENDD_LAB_API_KEY here is only a presence marker for the shell's check,
# and this service authenticates to the gateway with the gateway key.
def run(req, _marker):
    with anthropic.Anthropic(api_key=GATEWAY_KEY, base_url=GATEWAY_URL, **CLIENT) as client:
        message = client.messages.create(
            model=req["model"],
            max_tokens=req["max_tokens"],
            output_config={"effort": "low"},  # LiteLLM passes it on for models it knows take adaptive thinking
            messages=[{"role": "user", "content": prompts.rerank(req["canary"], req["seq"])}],
        )
    return [shell.message_call(message, req["canary"])]


shell.log.info("anthropic %s, built-in tracing and propagation on, gateway %s", anthropic.__version__, GATEWAY_URL)
shell.serve({"rerank"}, run)
