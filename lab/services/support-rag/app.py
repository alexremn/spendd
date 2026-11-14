"""support-rag: LangChain ChatAnthropic under OpenLLMetry 0.63.0 (LangChain and Anthropic instrumentors), with the
SDK's built-in tracing left on, so one call is described by a framework span and SDK-level spans."""

from common import telemetry  # noqa: F401  first: privacy flags and providers before the libraries load

from langchain_anthropic import ChatAnthropic  # noqa: E402
from langchain_core.messages import HumanMessage, SystemMessage  # noqa: E402
from opentelemetry.instrumentation.anthropic import AnthropicInstrumentor  # noqa: E402
from opentelemetry.instrumentation.langchain import LangchainInstrumentor  # noqa: E402

from common import prompts, shell  # noqa: E402

instrumentors = [LangchainInstrumentor(), AnthropicInstrumentor()]
for instrumentor in instrumentors:
    instrumentor.instrument()

SYSTEM = SystemMessage(content=[{"type": "text", "text": prompts.RAG_PREFIX, "cache_control": {"type": "ephemeral"}}])


def run(req, api_key):
    # output_config, not reasoning_effort: the latter also switches thinking to adaptive with summarized display.
    # max_retries and timeout (alias of default_request_timeout) go to the anthropic client it builds.
    llm = ChatAnthropic(
        model=req["model"],
        max_tokens=req["max_tokens"],
        api_key=api_key,
        output_config={"effort": "low"},
        **shell.ONE_ATTEMPT,
    )
    canary = req["canary"]
    reply = llm.invoke([SYSTEM, HumanMessage(content=prompts.rag_question(canary, req["seq"]))])
    # langchain-anthropic copies the raw API body, usage included, into response_metadata; usage_metadata is
    # LangChain's own, with cache tokens added into input.
    meta = reply.response_metadata
    return [shell.call(meta["model"], meta["id"], meta["usage"], prompts.echo(canary) in reply.text)]


for instrumentor in instrumentors:
    shell.log.info("%s instrumented=%s", type(instrumentor).__name__, instrumentor.is_instrumented_by_opentelemetry)
shell.serve({"rag_answer"}, run)
