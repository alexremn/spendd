"""The HTTP contract of every lab service (lab/PLAN.md, Interfaces), on port 8080."""

import json
import logging
import os
import re
import signal
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from opentelemetry import trace

from common import telemetry
from common.prompts import echo

# Libraries log at WARNING and up only; some log request bodies at DEBUG.
logging.basicConfig(level=logging.WARNING, format="%(asctime)s %(levelname)s %(name)s %(message)s")
log = logging.getLogger("lab")
log.setLevel(logging.INFO)

MODELS = ("claude-haiku-5-5", "claude-sonnet-5-5")  # tuples: `in` on an unhashable value must not raise
# The canary goes into prompts verbatim, so only this shape is accepted; lab-check scans for the prefix.
CANARY = re.compile(r"SPENDD-CANARY-[A-Za-z0-9-]{1,100}")
MAX_BODY = 64 * 1024
# Hard ceilings where the spending happens, whatever the driver sends.
MAX_TOKENS = 1024
MAX_TURNS = 5
# Every Anthropic client, also those a library builds: one attempt per call, so each call the provider bills is one
# the driver counts, and no call hangs past the timeout (seconds).
ONE_ATTEMPT = {"max_retries": 0, "timeout": 120}


def call(model, response_id, usage, echoed):
    """One /run entry from a usage dict as the Messages API returned it (input_tokens excludes cache).

    `echoed`: whether the final reply contains the marker the prompt asked for. Only the boolean leaves.
    """
    details = usage.get("output_tokens_details") or {}
    return {
        "model": model,
        "response_id": response_id,
        "echoed": echoed,
        "usage": {
            "input_tokens": usage["input_tokens"],
            "output_tokens": usage["output_tokens"],
            "cache_read_input_tokens": usage.get("cache_read_input_tokens") or 0,
            "cache_creation_input_tokens": usage.get("cache_creation_input_tokens") or 0,
            "thinking_tokens": details.get("thinking_tokens"),
        },
    }


def message_call(message, canary):
    """The entry for an Anthropic SDK Message: its text blocks are the reply, thinking blocks are not."""
    text = "".join(block.text for block in message.content if block.type == "text")
    return call(message.model, message.id, message.usage.model_dump(), echo(canary) in text)


def valid(req, scenarios):
    def bounded(key, ceiling):
        return type(req.get(key)) is int and 1 <= req[key] <= ceiling

    return (
        isinstance(req, dict)
        and req.get("scenario") in scenarios
        and req.get("model") in MODELS
        and bounded("max_tokens", MAX_TOKENS)
        and bounded("max_turns", MAX_TURNS)
        and type(req.get("seq")) is int
        and req["seq"] >= 0
        and isinstance(req.get("canary"), str)
        and CANARY.fullmatch(req["canary"]) is not None
    )


class Handler(BaseHTTPRequestHandler):
    scenarios: tuple = ()
    run = None

    def send(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path == "/healthz":
            return self.send(200, {"service": telemetry.SERVICE})
        self.send(404, {"error": "not_found"})

    def do_POST(self):
        if self.path == "/selftest":
            return self.selftest()
        if self.path == "/flush":
            # Both flushes run even if the first one fails.
            ok = all([telemetry.tracer_provider.force_flush(), telemetry.meter_provider.force_flush()])
            return self.send(200, {"ok": True}) if ok else self.send(500, {"error": "flush_failed"})
        if self.path == "/run":
            return self.handle_run()
        self.send(404, {"error": "not_found"})

    def selftest(self):
        tracer = trace.get_tracer("lab")
        # A sampler may drop the span (chat-frontend keeps 10%), so emit until one is recorded.
        while True:
            with tracer.start_as_current_span("lab.selftest") as span:
                if span.is_recording():
                    break
        self.send(200, {"ok": True})

    def handle_run(self):
        try:
            length = int(self.headers.get("Content-Length") or 0)
            req = json.loads(self.rfile.read(length)) if 0 < length <= MAX_BODY else None
        except (ValueError, RecursionError):  # RecursionError: deeply nested JSON
            req = None
        if not valid(req, self.scenarios):
            return self.send(400, {"error": "bad_request"})
        key = os.environ.get("SPENDD_LAB_API_KEY")
        if not key:
            return self.send(503, {"error": "no_api_key"})
        try:
            calls = self.run(req, key)
        except Exception as error:  # only the type leaves the process: messages may quote the request
            log.error("run failed: %s", type(error).__name__)
            return self.send(500, {"error": type(error).__name__})
        self.send(200, {"calls": calls})


def serve(scenarios, run):
    """Serve the contract. `run(req, api_key)` makes the provider calls and returns their `call()` entries."""
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))  # exit through atexit, which flushes the providers
    handler = type("ServiceHandler", (Handler,), {"scenarios": tuple(scenarios), "run": staticmethod(run)})
    log.info("%s serving scenarios %s on :8080", telemetry.SERVICE, sorted(scenarios))
    ThreadingHTTPServer(("", 8080), handler).serve_forever()
