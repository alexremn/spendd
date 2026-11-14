"""legacy-batch: anthropic 0.71.0, which predates built-in tracing, under OpenLLMetry 0.47.5."""

from common import telemetry  # noqa: F401  first: privacy flags and providers before the SDK loads

import anthropic  # noqa: E402
from opentelemetry.instrumentation.anthropic import AnthropicInstrumentor  # noqa: E402

from common import prompts, shell  # noqa: E402

instrumentor = AnthropicInstrumentor()
instrumentor.instrument()


def run(req, api_key):
    canary, seq = req["canary"], req["seq"]
    if req["scenario"] == "classify_cached":
        system = [{"type": "text", "text": prompts.CLASSIFY_PREFIX, "cache_control": {"type": "ephemeral"}}]
        content = prompts.classify(canary, seq, 60)
    else:
        system = anthropic.NOT_GIVEN
        content = prompts.classify(canary, seq, 440)
    with anthropic.Anthropic(api_key=api_key, **shell.ONE_ATTEMPT) as client:
        message = client.messages.create(
            model=req["model"],
            max_tokens=req["max_tokens"],
            system=system,
            messages=[{"role": "user", "content": content}],
            extra_body={"output_config": {"effort": "low"}},  # 0.71.0 predates the parameter
        )
    return [shell.message_call(message, canary)]


shell.log.info(
    "anthropic %s, AnthropicInstrumentor instrumented=%s", anthropic.__version__, instrumentor.is_instrumented_by_opentelemetry
)
shell.serve({"classify", "classify_cached"}, run)
