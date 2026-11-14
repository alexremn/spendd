"""chat-frontend: the official OTel Anthropic instrumentation with the SDK's own tracing off; traces sampled at 10%."""

import os

# Read when the tracer provider is built, so before the bootstrap. Metrics are not sampled.
os.environ.update({"OTEL_TRACES_SAMPLER": "traceidratio", "OTEL_TRACES_SAMPLER_ARG": "0.1"})

from common import telemetry  # noqa: F401, E402  privacy flags and providers before the SDK loads

import anthropic  # noqa: E402
from opentelemetry.instrumentation.genai.anthropic import AnthropicInstrumentor  # noqa: E402

from common import prompts, shell  # noqa: E402

instrumentor = AnthropicInstrumentor()
instrumentor.instrument()


def run(req, api_key):
    # The package's README: with anthropic 2.x, turn the SDK's tracing off or every call is traced twice.
    with anthropic.Anthropic(api_key=api_key, open_telemetry=False, **shell.ONE_ATTEMPT) as client:
        message = client.messages.create(
            model=req["model"],
            max_tokens=req["max_tokens"],
            output_config={"effort": "low"},
            messages=[{"role": "user", "content": prompts.chat(req["canary"], req["seq"])}],
        )
    return [shell.message_call(message, req["canary"])]


shell.log.info(
    "anthropic %s, genai AnthropicInstrumentor instrumented=%s, sampler=%s",
    anthropic.__version__,
    instrumentor.is_instrumented_by_opentelemetry,
    telemetry.tracer_provider.sampler.get_description(),
)
shell.serve({"chat_reply"}, run)
