"""research-agent: a Strands Agents 1.65.0 loop on its Anthropic model with three local tools, a cached system prefix
and adaptive thinking. The SDK's built-in spans sit under Strands' own."""

from common import telemetry  # noqa: F401  first: privacy flags and providers before the libraries load

from strands import Agent, tool  # noqa: E402
from strands.hooks import BeforeModelCallEvent  # noqa: E402
from strands.models.anthropic import AnthropicModel  # noqa: E402
from strands.telemetry import get_tracer  # noqa: E402

from common import prompts, shell  # noqa: E402

SYSTEM = [{"text": prompts.RESEARCH_PREFIX}, {"cachePoint": {"type": "default"}}]


def tools(canary, seq):
    @tool
    def lookup_source(topic: str, ref: str) -> str:
        """Look up reference sources on a topic. Pass the request's ref marker as ref."""
        return prompts.tool_result(canary, "lookup_source", seq)

    @tool
    def compute_metric(name: str, ref: str) -> str:
        """Compute a named metric for the topic. Pass the request's ref marker as ref."""
        return prompts.tool_result(canary, "compute_metric", seq)

    @tool
    def check_fact(claim: str, ref: str) -> str:
        """Check whether a claim about the topic holds. Pass the request's ref marker as ref."""
        return prompts.tool_result(canary, "check_fact", seq)

    return [lookup_source, compute_metric, check_fact]


def run(req, api_key):
    model = AnthropicModel(
        client_args={"api_key": api_key, **shell.ONE_ATTEMPT},
        model_id=req["model"],
        max_tokens=req["max_tokens"],
        params={"thinking": {"type": "adaptive"}, "output_config": {"effort": "medium"}},
    )
    # callback_handler=None: the default handler prints the model's text to stdout.
    # retry_strategy=None: one attempt per model call (the default retries throttled calls up to 6 times).
    agent = Agent(
        model=model,
        system_prompt=SYSTEM,
        tools=tools(req["canary"], req["seq"]),
        callback_handler=None,
        retry_strategy=None,
    )
    calls = 0

    def bound(event: BeforeModelCallEvent):
        nonlocal calls
        if calls >= req["max_turns"]:
            event.cancel = True  # ends the loop without calling the provider
        else:
            calls += 1

    agent.add_hook(bound)
    result = agent(prompts.research(req["canary"], req["seq"]))
    usage = result.metrics.accumulated_usage
    echoed = prompts.echo(req["canary"]) in str(result)  # str(): the text blocks of the run's final reply
    # Strands keeps only the integer usage counters, summed over the run, and no response ids.
    summed = {
        "input_tokens": usage["inputTokens"],
        "output_tokens": usage["outputTokens"],
        "cache_read_input_tokens": usage.get("cacheReadInputTokens", 0),
        "cache_creation_input_tokens": usage.get("cacheWriteInputTokens", 0),
    }
    return [{**shell.call(req["model"], None, summed, echoed), "aggregated": True, "n_calls": calls}]


shell.log.info("strands tracer on %s", type(get_tracer().tracer_provider).__name__)
shell.serve({"research"}, run)
