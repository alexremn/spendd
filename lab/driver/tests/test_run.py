import gc
import json
import re
import socket
import threading
import time
from datetime import datetime, timezone
from decimal import Decimal

import pytest

from driver.budget import Ledger, call_cost, usd
from driver.run import PARTIAL, CallFailed, load_plan, main, plan_jobs, services

PLAN = load_plan()
NOON = datetime(2026, 11, 14, 12, 0, tzinfo=timezone.utc)
SCENARIOS = {(s["service"], s["scenario"], s["model"]): s for s in PLAN["scenarios"]}


def worst_calls(s):
    """The most usage a job can report: every token at the dearest rate, every turn at max_tokens."""
    return [{"model": s["model"], "response_id": f"msg_{t}",
             "usage": {"input_tokens": 0, "output_tokens": s["max_tokens"], "cache_read_input_tokens": 0,
                       "cache_creation_input_tokens": s["prompt_tokens"] + t * s.get("turn_growth_tokens", 0),
                       "thinking_tokens": None},
             "echoed": t == s["max_turns"] - 1}
            for t in range(s["max_turns"])]


class Stub:
    """Every service, in process. Each /run is billed at its worst case the moment it arrives,
    failed or not, which is the most the provider could charge."""

    def __init__(self, respond=None, delay=0.0, billed=Decimal(0), gate=0):
        self.respond = respond or (lambda payload, calls: {"calls": calls})
        self.delay = delay
        self.lock = threading.Lock()
        self.billed = billed
        self.peak_billed = billed
        self.in_flight = self.peak_in_flight = 0
        self.runs = []
        self.timeouts = []
        self.free = []
        # The first `gate` requests wait until that many are in flight at once, so a test of
        # concurrency does not depend on thread timing.
        self.gate = threading.Barrier(gate) if gate else None

    def __call__(self, method, service, path, payload=None, timeout=None):
        if path != "/run":
            self.free.append((method, service, path))
            return {"service": service} if path == "/healthz" else {}
        s = SCENARIOS[(service, payload["scenario"], payload["model"])]
        calls = worst_calls(s)
        with self.lock:
            self.runs.append(payload)
            self.timeouts.append((payload["max_turns"], timeout))
            self.billed += sum(call_cost(c["usage"], PLAN["prices"][s["model"]]) for c in calls)
            self.peak_billed = max(self.peak_billed, self.billed)
            self.in_flight += 1
            self.peak_in_flight = max(self.peak_in_flight, self.in_flight)
            gated = self.gate is not None and len(self.runs) <= self.gate.parties
        if gated:
            try:
                self.gate.wait(timeout=10)
            except threading.BrokenBarrierError:
                pass  # fewer were ever in flight; the test's peak_in_flight assert says so
        time.sleep(self.delay)
        with self.lock:
            self.in_flight -= 1
        return self.respond(payload, calls)


def run(argv, tmp_path, stub, cap=None, now=NOON):
    env = {} if cap is None else {"LAB_BUDGET_USD": cap}
    return main(argv, http=stub, now=lambda: now, env=env, work=tmp_path)


def ledger(tmp_path):
    return Ledger(tmp_path / "ledger.jsonl")


def summary(tmp_path, name):
    return json.loads((tmp_path / "out" / f"{name}-summary.json").read_text())


def test_plan_counts():
    assert len(plan_jobs(PLAN, "day1")) == 1430
    assert len(plan_jobs(PLAN, "day2")) == 858
    assert len(plan_jobs(PLAN, "day3")) == 2002
    pre = plan_jobs(PLAN, "preflight")
    assert len(pre) == len({(j.service, j.scenario, j.model) for j in pre}) == 10
    legacy = {j.scenario for j in plan_jobs(PLAN, "day1") if j.service == "legacy-batch"}
    assert legacy == {"classify", "classify_cached"}
    assert len(services(PLAN)) == 6
    # The services reject anything above these.
    assert all(s["max_tokens"] <= 1024 and s["max_turns"] <= 5 for s in PLAN["scenarios"])


def test_job_timeout_outlasts_every_provider_call_the_job_may_make(tmp_path):
    stub = Stub()
    assert run(["preflight"], tmp_path, stub) == 0
    assert sorted(set(stub.timeouts)) == [(1, 180), (5, 660)]
    assert all(timeout > turns * 120 for turns, timeout in stub.timeouts)


def test_abort_when_a_call_is_answered_by_another_model(tmp_path):
    swap = {"claude-haiku-5-5": "claude-sonnet-5-5", "claude-sonnet-5-5": "claude-haiku-5-5"}

    def respond(payload, calls):
        return {"calls": [{**c, "model": swap[payload["model"]]} for c in calls]}
    stub = Stub(respond=respond, delay=0.02)
    assert run(["preflight"], tmp_path, stub) == 1
    outcome = summary(tmp_path, "preflight")["outcome"]
    assert re.fullmatch(r"aborted: #\d+ \S+ claude-\w+-5-5 was answered by claude-\w+-5-5", outcome)
    assert len(stub.runs) <= 4, "nothing starts after the first mismatch is seen"
    records = ledger(tmp_path).records
    asked = {r["attempt"]: r["model"] for r in records if r["type"] == "done"}
    calls = [r for r in records if r["type"] == "call"]
    assert calls and all(r["model"] == swap[asked[r["attempt"]]] for r in calls)
    # Counted at the price of the model that answered, not the one the job reserved for.
    assert all(Decimal(r["cost_usd"]) == call_cost(r["usage"], PLAN["prices"][r["model"]]) for r in calls)
    assert ledger(tmp_path).spent() == sum(Decimal(r["cost_usd"]) for r in calls)


@pytest.mark.parametrize("earlier", ["capture/day1/traces.jsonl", "capture/preflight/logs.jsonl",
                                     "capture/traces.jsonl", "out/day1-summary.json"])
def test_missing_ledger_with_earlier_output_refuses(tmp_path, capsys, earlier):
    path = tmp_path / earlier
    path.parent.mkdir(parents=True)
    path.write_text("" if earlier.startswith("out/") else "{}\n")
    stub = Stub()
    assert run(["preflight"], tmp_path, stub) == 2
    assert run(["run", "--day", "1"], tmp_path, stub) == 2
    assert run(["run", "--day", "1", "--dry-run"], tmp_path, stub) == 2
    text = capsys.readouterr()
    assert "ledger.jsonl is gone" in text.err and "can no longer be bounded" in text.err
    assert "can no longer be bounded" in text.out, "the dry run says why a real run would refuse"
    assert stub.runs == [] and stub.free == []
    assert not (tmp_path / "ledger.jsonl").exists()


def test_missing_ledger_without_paid_output_starts(tmp_path):
    for name, text in [("capture/selftest/traces.jsonl", "{}\n"), ("capture/selftest-stack/traces.jsonl", "{}\n"),
                       ("capture/day1/traces.jsonl", "")]:
        (tmp_path / name).parent.mkdir(parents=True, exist_ok=True)
        (tmp_path / name).write_text(text)
    assert run(["preflight"], tmp_path, Stub()) == 0


def test_a_run_that_starts_nothing_still_leaves_its_ledger(tmp_path, capsys):
    stub = Stub()
    assert run(["run", "--day", "1"], tmp_path, stub, cap="0") == PARTIAL
    assert (tmp_path / "out" / "day1-summary.json").exists() and (tmp_path / "ledger.jsonl").exists()
    assert run(["run", "--day", "1"], tmp_path, stub, cap="0") == PARTIAL
    assert "is gone" not in capsys.readouterr().err
    assert stub.runs == []


def test_cap_holds_with_max_usage_and_four_workers(tmp_path):
    stub = Stub(delay=0.005, gate=4)
    assert run(["run", "--day", "1"], tmp_path, stub, cap="1") == PARTIAL
    spent = ledger(tmp_path).spent()
    assert stub.peak_in_flight == 4
    assert stub.peak_billed <= Decimal(1)
    assert spent == stub.billed <= Decimal(1)
    # It stopped only because the next job did not fit.
    done = ledger(tmp_path).done_jobs("day1")
    rest = [j for j in plan_jobs(PLAN, "day1") if j.key not in done]
    assert rest and spent + rest[0].reserve > Decimal(1)
    assert summary(tmp_path, "day1")["outcome"].startswith("stopped at the cap")


BIG_JOBS_ONLY = """
version: 1
day_multipliers: {1: 1.0}
prices:
  claude-sonnet-5-5: {input: 2, output: 10, cache_read: 0.10, cache_write: 2.50}
scenarios:
  - {service: research-agent, scenario: research, model: claude-sonnet-5-5, calls: 20,
     max_tokens: 1024, max_turns: 5, prompt_tokens: 6000, turn_growth_tokens: 1600}
"""


def test_in_flight_reserves_count_against_the_cap(tmp_path):
    plan = tmp_path / "plan.yaml"
    plan.write_text(BIG_JOBS_ONLY)
    stub = Stub(delay=0.05)
    # Each job reserves $0.1662: two fit under $0.40; four in flight at once would not.
    assert main(["run", "--day", "1"], http=stub, now=lambda: NOON, env={"LAB_BUDGET_USD": "0.4"},
                work=tmp_path, plan_path=plan) == PARTIAL
    assert len(stub.runs) == 2 and stub.peak_in_flight == 2
    assert stub.peak_billed == Decimal("0.3324")


def test_cap_holds_across_restarts(tmp_path):
    first = Stub(delay=0.002)
    assert run(["run", "--day", "1"], tmp_path, first, cap="0.5") == PARTIAL
    second = Stub(delay=0.002, billed=first.billed)
    assert run(["run", "--day", "1"], tmp_path, second, cap="1") == PARTIAL
    assert second.peak_billed <= Decimal(1)
    assert ledger(tmp_path).spent() == second.billed <= Decimal(1)
    seqs = [{p["seq"] for p in s.runs} for s in (first, second)]
    assert seqs[0] and seqs[1] and not seqs[0] & seqs[1], "a resumed day must not repeat done jobs"
    third = Stub()
    assert run(["run", "--day", "1"], tmp_path, third, cap="0.5") == PARTIAL
    assert third.runs == []


def test_driver_killed_mid_request_still_counts(tmp_path):
    jobs = plan_jobs(PLAN, "day1")
    with (tmp_path / "ledger.jsonl").open("w") as f:
        for j in jobs[:4]:
            f.write(json.dumps({"type": "reserve", "run": "day1", "date": "2026-11-14", "job": j.seq,
                                "attempt": f"dead{j.seq}", "reserve_usd": str(j.reserve)}) + "\n")
    killed = sum(j.reserve for j in jobs[:4])
    stub = Stub(billed=killed)
    assert run(["run", "--day", "1"], tmp_path, stub, cap="0.8") == PARTIAL
    assert stub.peak_billed <= Decimal("0.8")
    assert ledger(tmp_path).spent() == stub.billed


def fail_every_third_first_attempt():
    seen = set()

    def respond(payload, calls):
        first = payload["seq"] not in seen
        seen.add(payload["seq"])
        if first and payload["seq"] % 3 == 0:
            raise CallFailed("http 529 overloaded_error")
        return {"calls": calls}
    return respond


def fail(payload, calls):
    raise CallFailed("http 500 api_error")


def test_failed_attempts_hold_their_reserve(tmp_path):
    stub = Stub(respond=fail_every_third_first_attempt())
    assert run(["run", "--day", "1"], tmp_path, stub, cap="0.6") == PARTIAL
    records = ledger(tmp_path).records
    unconfirmed = [r for r in records if r["type"] == "unconfirmed"]
    assert unconfirmed
    calls = sum(Decimal(r["cost_usd"]) for r in records if r["type"] == "call")
    held = sum(Decimal(r["reserve_usd"]) for r in unconfirmed)
    assert ledger(tmp_path).spent() == calls + held == stub.billed
    assert stub.peak_billed <= Decimal("0.6")
    attempts = [p["seq"] for p in stub.runs]
    assert max(attempts.count(seq) for seq in attempts) == 2, "one retry, never more"
    assert summary(tmp_path, "day1")["run_unconfirmed_usd"] == usd(held)


def test_unconfirmed_spend_still_counts_after_a_restart(tmp_path):
    assert run(["run", "--day", "1"], tmp_path, Stub(respond=fail)) == 1
    held = ledger(tmp_path).spent()
    assert held > 0
    first = plan_jobs(PLAN, "day1")[0]
    blocked = Stub()
    assert run(["run", "--day", "1"], tmp_path, blocked, cap=usd(held + first.reserve - Decimal("0.0000001"))) == PARTIAL
    assert blocked.runs == []
    assert summary(tmp_path, "day1")["outcome"].startswith("stopped at the cap")
    fits = Stub(delay=0.01)
    assert run(["run", "--day", "1"], tmp_path, fits, cap=usd(held + first.reserve)) == PARTIAL
    assert [p["seq"] for p in fits.runs] == [first.seq]


def test_job_that_fails_twice_is_given_up_and_fails_the_run(tmp_path):
    def respond(payload, calls):
        if payload["seq"] == 2:
            raise CallFailed("timeout")
        return {"calls": calls}
    assert run(["preflight"], tmp_path, Stub(respond=respond)) == 1
    unconfirmed = [r for r in ledger(tmp_path).records if r["type"] == "unconfirmed"]
    assert [r["job"] for r in unconfirmed] == [2, 2]
    assert "1 jobs failed twice" in summary(tmp_path, "preflight")["outcome"]


@pytest.mark.parametrize("respond", [
    fail,
    lambda p, c: {"oops": True},
    lambda p, c: {"calls": []},
    lambda p, c: ["not", "an", "object"],
])
def test_abort_after_five_failures_in_a_row(tmp_path, respond):
    stub = Stub(respond=respond)
    assert run(["run", "--day", "1"], tmp_path, stub) == 1
    unconfirmed = [r for r in ledger(tmp_path).records if r["type"] == "unconfirmed"]
    assert 5 <= len(unconfirmed) == len(stub.runs) <= 5 + 3
    assert summary(tmp_path, "day1")["outcome"].startswith("aborted: 5 failures in a row")
    assert ledger(tmp_path).spent() == sum(Decimal(r["reserve_usd"]) for r in unconfirmed)


def bad_usage(field, value):
    def respond(payload, calls):
        calls[0]["usage"][field] = value
        return {"calls": calls}
    return respond


@pytest.mark.parametrize("respond", [
    lambda p, c: {"calls": [{"model": c[0]["model"], "response_id": "x"}]},
    bad_usage("output_tokens", -1),
    bad_usage("input_tokens", 2.5),
    bad_usage("cache_read_input_tokens", None),
    lambda p, c: {"calls": [{**c[0], "model": "claude-opus-5-5"}]},
    lambda p, c: {"calls": [{k: v for k, v in c[0].items() if k != "echoed"}]},
    lambda p, c: {"calls": [{**c[0], "echoed": "yes"}]},
    lambda p, c: {"calls": [{**c[0], "echoed": None}]},
])
def test_abort_on_uncountable_response(tmp_path, respond):
    stub = Stub(respond=respond)
    assert run(["run", "--day", "1"], tmp_path, stub) == 1
    records = ledger(tmp_path).records
    assert not [r for r in records if r["type"] == "call"]
    assert 1 <= len([r for r in records if r["type"] == "unconfirmed"]) == len(stub.runs) <= 4
    assert summary(tmp_path, "day1")["outcome"].startswith("aborted")


def test_abort_when_a_job_costs_more_than_its_reserve(tmp_path):
    stub = Stub(respond=bad_usage("output_tokens", 1_000_000), delay=0.02)
    assert run(["preflight"], tmp_path, stub) == 1
    assert "more than its reserve" in summary(tmp_path, "preflight")["outcome"]
    records = ledger(tmp_path).records
    assert len(stub.runs) <= 4, "nothing starts after the overrun is seen"
    assert ledger(tmp_path).spent() == sum(Decimal(r["cost_usd"]) for r in records if r["type"] == "call")
    assert ledger(tmp_path).spent() > sum(Decimal(r["reserve_usd"]) for r in records if r["type"] == "reserve")


def test_abort_when_a_job_makes_more_calls_than_max_turns(tmp_path):
    def respond(payload, calls):
        if payload["scenario"] == "research":
            return {"calls": [{**calls[0], "aggregated": True, "n_calls": payload["max_turns"] + 1}]}
        return {"calls": calls}
    assert run(["preflight"], tmp_path, Stub(respond=respond)) == 1
    assert "provider calls with max_turns 5" in summary(tmp_path, "preflight")["outcome"]


def test_abort_on_bad_n_calls(tmp_path):
    assert run(["preflight"], tmp_path, Stub(respond=lambda p, c: {"calls": [{**c[0], "n_calls": "3"}]})) == 1
    assert summary(tmp_path, "preflight")["outcome"].startswith("aborted")


def test_accounting_matches_after_reload_when_jobs_cost_less_than_reserved(tmp_path):
    def half(payload, calls):
        for c in calls:
            c["usage"]["output_tokens"] //= 2
        return {"calls": calls}
    stub = Stub(respond=half, delay=0.003, gate=4)
    assert run(["run", "--day", "1"], tmp_path, stub, cap="1") == PARTIAL
    records = ledger(tmp_path).records
    spent = ledger(tmp_path).spent()
    assert spent == sum(Decimal(r["cost_usd"]) for r in records if r["type"] == "call") <= Decimal(1)
    assert summary(tmp_path, "day1")["ledger_spent_usd"] == usd(spent)
    done = ledger(tmp_path).done_jobs("day1")
    rest = [j for j in plan_jobs(PLAN, "day1") if j.key not in done]
    assert rest and spent + rest[0].reserve > Decimal(1)
    assert stub.peak_in_flight == 4


def test_a_second_driver_is_refused(tmp_path):
    from driver.budget import lock
    held = lock(tmp_path)
    stub = Stub()
    assert run(["preflight"], tmp_path, stub) == 2
    assert stub.runs == [] and stub.free == []
    held.close()
    assert run(["preflight"], tmp_path, stub) == 0
    # A refused run releases the lock at once, not when the garbage collector gets to it.
    gc.disable()
    try:
        late = datetime(2026, 11, 14, 23, 30, tzinfo=timezone.utc)
        assert run(["preflight"], tmp_path, Stub(), now=late) == 2
        assert run(["preflight"], tmp_path, Stub()) == 0
    finally:
        gc.enable()


def test_refuses_near_midnight_without_any_request(tmp_path):
    stub = Stub()
    late = datetime(2026, 11, 14, 23, 15, tzinfo=timezone.utc)
    assert run(["preflight"], tmp_path, stub, now=late) == 2
    assert run(["run", "--day", "1"], tmp_path, stub, now=late) == 2
    assert stub.runs == [] and stub.free == []
    assert not (tmp_path / "ledger.jsonl").exists()


def test_stops_when_the_clock_reaches_the_margin(tmp_path, capsys):
    ticks = iter([NOON] * 200)
    late = datetime(2026, 11, 14, 23, 16, tzinfo=timezone.utc)
    stub = Stub()
    assert main(["run", "--day", "1"], http=stub, now=lambda: next(ticks, late), env={}, work=tmp_path) == PARTIAL
    assert 0 < len(stub.runs) < 1430
    assert "within 45 minutes of UTC midnight" in summary(tmp_path, "day1")["outcome"]
    records = ledger(tmp_path).records
    reserves = [r for r in records if r["type"] == "reserve"]
    assert len(reserves) == len(stub.runs)
    closed = {r["attempt"] for r in records if r["type"] in ("done", "unconfirmed")}
    assert {r["attempt"] for r in reserves} == closed, "every started job was settled"
    err = capsys.readouterr().err
    assert "day1: partial (stopped: within 45 minutes of UTC midnight" in err and "Partial runs" in err


def test_day_dates(tmp_path):
    assert run(["preflight"], tmp_path, Stub()) == 0
    day1 = Stub()
    assert run(["run", "--day", "1"], tmp_path, day1, cap="0.5") == PARTIAL
    assert day1.runs, "preflight on the same date does not block day 1"
    (tmp_path / "bill").mkdir()
    (tmp_path / "bill" / "day1.ok").touch()
    stub = Stub()
    assert run(["run", "--day", "2"], tmp_path, stub) == 2, "day 2 on day 1's date"
    tomorrow = datetime(2026, 11, 15, 12, 0, tzinfo=timezone.utc)
    assert run(["run", "--day", "1"], tmp_path, stub, now=tomorrow) == 2, "day 1 continued on another date"
    assert stub.runs == []
    assert run(["run", "--day", "2"], tmp_path, stub, cap="0.8", now=tomorrow) == PARTIAL
    assert stub.runs
    assert run(["run", "--day", "4"], tmp_path, Stub(), now=tomorrow) == 2


def test_dry_run_makes_no_network_call(tmp_path, monkeypatch, capsys):
    def no_network(*args, **kwargs):
        raise AssertionError("network call during a dry run")
    monkeypatch.setattr(socket, "socket", no_network)
    monkeypatch.setattr(socket, "create_connection", no_network)
    monkeypatch.setattr(socket, "getaddrinfo", no_network)
    for argv in (["preflight", "--dry-run"], ["run", "--day", "1", "--dry-run"]):
        assert main(argv, now=lambda: NOON, env={}, work=tmp_path) == 0
    out = capsys.readouterr().out
    assert "1430 jobs to start" in out and "worst case" in out
    assert not (tmp_path / "ledger.jsonl").exists()


def test_records_requests_and_privacy(tmp_path, capsys):
    seen = set()

    def respond(payload, calls):
        first = payload["seq"] not in seen
        seen.add(payload["seq"])
        if payload["scenario"] == "rerank" and payload["model"] == "claude-sonnet-5-5" and first:
            raise CallFailed("http 500 api_error")  # one retry, so the failure path prints too
        if payload["scenario"] == "research":
            return {"calls": [{**calls[-1], "aggregated": True, "n_calls": 5}]}
        return {"calls": calls}
    stub = Stub(respond=respond)
    assert run(["preflight"], tmp_path, stub) == 0
    out = capsys.readouterr()
    assert "retrying once" in out.out
    assert "SPENDD-CANARY-" not in out.out + out.err
    canaries = [p["canary"] for p in stub.runs]
    assert len(set(canaries)) == len(canaries) == 11, "a fresh canary per request, retries included"
    assert all(re.fullmatch(r"SPENDD-CANARY-[0-9a-f]{16}", c) for c in canaries)
    assert all(set(p) == {"scenario", "model", "max_tokens", "max_turns", "seq", "canary"} for p in stub.runs)
    text = (tmp_path / "ledger.jsonl").read_text() + (tmp_path / "out" / "preflight-summary.json").read_text()
    assert "SPENDD-CANARY-" not in text
    calls = [r for r in ledger(tmp_path).records if r["type"] == "call"]
    assert len(calls) == 10
    for r in calls:
        assert {"ts", "run", "date", "service", "scenario", "model", "response_id", "usage", "cost_usd",
                "echoed"} <= set(r)
        assert r["ts"].endswith("Z") and r["date"] == "2026-11-14" and r["run"] == "preflight"
        assert r["echoed"] is True
    research = [r for r in calls if r["scenario"] == "research"]
    assert all(r["aggregated"] is True and r["n_calls"] == 5 for r in research)
    flushed = {s for m, s, p in stub.free if p == "/flush"}
    assert flushed == set(services(PLAN))
    s = summary(tmp_path, "preflight")
    assert sum(row["calls"] for row in s["by_service_model"]) == 8 + 2 * 5
    assert s["echo_by_service"]["research-agent"] == {"calls": 10, "replies": 2, "echoed": 2}
    assert s["echo_by_service"]["legacy-batch"] == {"calls": 2, "replies": 2, "echoed": 2}


def silence(*names):
    """Services in `names` reply without the marker; the rest echo it on their final reply."""
    def respond(payload, calls):
        if SCENARIOS_BY_SERVICE[payload["scenario"]] in names:
            calls = [{**c, "echoed": False} for c in calls]
        return {"calls": calls}
    return respond


SCENARIOS_BY_SERVICE = {s["scenario"]: s["service"] for s in PLAN["scenarios"]}


def test_preflight_fails_after_flush_and_summary_when_a_service_never_echoes(tmp_path, capsys):
    stub = Stub(respond=silence("support-rag", "research-agent"))
    assert run(["preflight"], tmp_path, stub) == 1
    err = capsys.readouterr().err
    assert "no echoed reply from support-rag, research-agent" in err
    assert "completion-side leak check proves nothing for them" in err
    assert {s for m, s, p in stub.free if p == "/flush"} == set(services(PLAN))
    s = summary(tmp_path, "preflight")
    assert s["outcome"] == "completed"
    assert s["echo_by_service"]["support-rag"] == {"calls": 1, "replies": 1, "echoed": 0}
    assert s["echo_by_service"]["invoice-summarizer"] == {"calls": 2, "replies": 2, "echoed": 2}
    echoed = {r["service"]: r["echoed"] for r in ledger(tmp_path).records if r["type"] == "call"}
    assert echoed["support-rag"] is False and echoed["chat-frontend"] is True


def test_preflight_names_a_service_with_no_reply_at_all(tmp_path, capsys):
    def respond(payload, calls):
        if payload["scenario"] == "chat_reply":
            raise CallFailed("http 500 api_error")
        return {"calls": calls}
    assert run(["preflight"], tmp_path, Stub(respond=respond)) == 1
    assert "no echoed reply from chat-frontend;" in capsys.readouterr().err
    assert summary(tmp_path, "preflight")["echo_by_service"]["chat-frontend"] == {"calls": 0, "replies": 0, "echoed": 0}


def test_run_only_reports_echo_counts(tmp_path, capsys):
    assert run(["run", "--day", "1"], tmp_path, Stub(respond=silence(*services(PLAN))), cap="0.3") == PARTIAL
    out = capsys.readouterr()
    assert "day1: echoed replies invoice-summarizer 0/" in out.out
    assert "no echoed reply" not in out.err
    assert all(c["echoed"] == 0 and c["replies"] > 0 for c in summary(tmp_path, "day1")["echo_by_service"].values())


def test_selftest_is_free(tmp_path):
    stub = Stub()
    assert main(["selftest"], http=stub, now=lambda: NOON, env={}, work=tmp_path) == 0
    assert stub.runs == []
    for name in services(PLAN):
        assert [p for m, s, p in stub.free if s == name] == ["/healthz", "/selftest", "/flush"]


def test_stop_at_the_cap_exits_partial_with_a_reason(tmp_path, capsys):
    assert run(["run", "--day", "1"], tmp_path, Stub(), cap="0.2") == PARTIAL
    err = capsys.readouterr().err
    assert "day1: partial (stopped at the cap:" in err and "Partial runs" in err


@pytest.mark.parametrize("dry_run", [False, True])
def test_a_later_day_waits_for_the_previous_days_bill(tmp_path, capsys, dry_run):
    tomorrow = datetime(2026, 11, 15, 12, 0, tzinfo=timezone.utc)
    stub = Stub()
    argv = ["run", "--day", "2"] + (["--dry-run"] if dry_run else [])
    assert run(argv, tmp_path, stub, cap="0.3", now=tomorrow) == 2
    text = capsys.readouterr()
    assert "bill/day1.ok is missing" in text.out + text.err and "lab-bill" in text.out + text.err
    assert stub.runs == [] and stub.free == []
    (tmp_path / "bill").mkdir()
    (tmp_path / "bill" / "day1.ok").touch()
    assert run(argv, tmp_path, stub, cap="0.3", now=tomorrow) == (0 if dry_run else PARTIAL)
    assert bool(stub.runs) is not dry_run
    assert run(["run", "--day", "3", "--dry-run"], tmp_path, Stub(), now=tomorrow) == 2, "day 3 needs day2.ok"
