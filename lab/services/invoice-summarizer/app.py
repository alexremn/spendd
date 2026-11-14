"""invoice-summarizer: anthropic 2.8.0 and its built-in OpenTelemetry tracing, nothing else."""

from common import telemetry  # noqa: F401  first: privacy flags and providers before the SDK loads

import anthropic  # noqa: E402

from common import prompts, shell  # noqa: E402


def run(req, api_key):
    with anthropic.Anthropic(api_key=api_key, **shell.ONE_ATTEMPT) as client:
        message = client.messages.create(
            model=req["model"],
            max_tokens=req["max_tokens"],
            output_config={"effort": "low"},
            messages=[{"role": "user", "content": prompts.summarize(req["canary"], req["seq"])}],
        )
    return [shell.message_call(message, req["canary"])]


shell.log.info("anthropic %s, built-in tracing on", anthropic.__version__)
shell.serve({"summarize"}, run)
