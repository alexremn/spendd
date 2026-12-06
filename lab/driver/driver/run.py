"""The traffic driver: the only thing in the lab that starts paid work."""

import argparse
import http.client
import json
import os
import re
import secrets
import sys
import time
import urllib.error
import urllib.request
from collections import deque
from concurrent.futures import FIRST_COMPLETED, ThreadPoolExecutor, wait
from dataclasses import dataclass
from datetime import datetime, timezone
from decimal import ROUND_HALF_UP, Decimal
from fractions import Fraction
from pathlib import Path

from driver.budget import (
    USAGE_KEYS,
    Abort,
    Ledger,
    Refused,
    call_cost,
    cap_from_env,
    check_bill,
    check_call,
    check_clock,
    check_day,
    check_ledger_kept,
    load_yaml,
    lock,
    usd,
    worst_case,
)

PLAN = Path(__file__).resolve().parent.parent / "plan.yaml"
WORK = Path("/work")
WORKERS = 4
# Services make one provider attempt per call with this timeout; a job may make max_turns calls.
PROVIDER_CALL_TIMEOUT_S = 120
JOB_TIMEOUT_MARGIN_S = 60
FREE_TIMEOUT_S = 30
HEALTHY_WITHIN_S = 60
MAX_CONSECUTIVE_FAILURES = 5
PROGRESS_EVERY = 100
# Exit status of a run that stopped before its last job (cap or midnight margin); 1 is a failure,
# 2 a refusal. See "Partial runs" in lab/PLAN.md.
PARTIAL = 3


class CallFailed(Exception):
    """A request failed in a way that may still have been billed."""


_ERROR_TYPE = re.compile(r"[A-Za-z][A-Za-z0-9_.]{0,63}")


def http_json(method, service, path, payload=None, timeout=FREE_TIMEOUT_S):
    data = None if payload is None else json.dumps(payload).encode()
    req = urllib.request.Request(
        f"http://{service}:8080{path}", data=data, method=method,
        headers={"Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            body = resp.read()
    except urllib.error.HTTPError as e:
        # Only a bare error type is ever echoed: no hyphen, so never a canary or a key.
        try:
            kind = json.loads(e.read()).get("error")
        except (ValueError, AttributeError, OSError, http.client.HTTPException):
            kind = None
        kind = kind if isinstance(kind, str) and _ERROR_TYPE.fullmatch(kind) else "?"
        raise CallFailed(f"http {e.code} {kind}") from None
    except TimeoutError:
        raise CallFailed("timeout") from None
    except (OSError, http.client.HTTPException) as e:
        raise CallFailed(f"connection error ({type(e).__name__})") from None
    try:
        return json.loads(body)
    except ValueError:
        raise CallFailed("malformed response") from None


def utc_now():
    return datetime.now(timezone.utc)


@dataclass(frozen=True)
class Job:
    seq: int
    service: str
    scenario: str
    model: str
    max_tokens: int
    max_turns: int
    reserve: Decimal
    expected: Decimal

    @property
    def key(self):
        return (self.seq, self.service, self.scenario, self.model)

    def label(self):
        return f"#{self.seq} {self.service}/{self.scenario} {self.model}"


def job_timeout(job):
    """Longer than the service can legitimately take, so the driver never gives up on a job that
    is still spending."""
    return job.max_turns * PROVIDER_CALL_TIMEOUT_S + JOB_TIMEOUT_MARGIN_S


def load_plan(path=PLAN):
    plan = load_yaml(path)
    for s in plan["scenarios"]:
        if s["model"] not in plan["prices"]:
            raise Refused(f"plan.yaml: no price for {s['model']}")
    return plan


def services(plan):
    return list(dict.fromkeys(s["service"] for s in plan["scenarios"]))


def plan_jobs(plan, run):
    """Numbered jobs for a run, each scenario spread evenly across it. The numbering depends on
    plan.yaml only, so a re-run of the same day skips exactly the jobs already done."""
    spread = []
    for index, s in enumerate(plan["scenarios"]):
        if run == "preflight":
            n = 1
        else:
            multiplier = plan["day_multipliers"][int(run[3:])]
            n = int((s["calls"] * multiplier).to_integral_value(ROUND_HALF_UP))
        spread += [(Fraction(2 * i + 1, 2 * n), index, s) for i in range(n)]
    spread.sort(key=lambda e: e[:2])
    jobs = []
    for seq, (_, _, s) in enumerate(spread, 1):
        price = plan["prices"][s["model"]]
        expected = {k: s.get("expected", {}).get(k, 0) for k in USAGE_KEYS}
        jobs.append(Job(seq, s["service"], s["scenario"], s["model"], s["max_tokens"],
                        s["max_turns"], worst_case(s, price), call_cost(expected, price)))
    return jobs


def stamp(now):
    return {"ts": now.isoformat(timespec="milliseconds").replace("+00:00", "Z"),
            "date": now.date().isoformat()}


class Runner:
    """Starts jobs only while spent + reserved in flight + the next reserve fits under the cap.

    All ledger writes and budget arithmetic happen on the calling thread; workers only make
    the HTTP request, so the accounting needs no locks.
    """

    def __init__(self, run, prices, ledger, cap, http, now):
        self.run, self.prices, self.ledger, self.cap = run, prices, ledger, cap
        self.http, self.now = http, now
        self.spent = ledger.spent()
        self.in_flight = Decimal(0)
        self.pending = {}
        self.todo = deque()
        self.failures_in_a_row = 0
        self.failed_jobs = set()
        self.started = 0
        self.stopped = None

    def fits(self, reserve):
        return self.spent + self.in_flight + reserve <= self.cap

    def record(self, kind, job, attempt, **fields):
        self.ledger.append({"type": kind, "run": self.run, "job": job.seq, "attempt": attempt,
                            "service": job.service, "scenario": job.scenario, "model": job.model,
                            **stamp(self.now()), **fields})

    def execute(self, jobs):
        self.todo.extend((job, 1) for job in jobs)
        with ThreadPoolExecutor(WORKERS) as pool:
            try:
                while self.pending or (self.todo and not self.stopped):
                    self.settle(block=False)
                    if not self.todo or self.stopped:
                        self.settle(block=True)
                        continue
                    job, attempt_no = self.todo[0]
                    try:
                        check_clock(self.now())
                    except Refused as e:
                        self.stopped = f"stopped: {e}; {len(self.todo)} jobs not started"
                        continue
                    if len(self.pending) < WORKERS and self.fits(job.reserve):
                        self.todo.popleft()
                        self.submit(pool, job, attempt_no)
                    elif self.pending:
                        self.settle(block=True)
                    else:
                        self.stopped = (
                            f"stopped at the cap: {job.label()} reserves ${usd(job.reserve)}, "
                            f"${money(self.spent)} of ${self.cap} already counted; "
                            f"{len(self.todo)} jobs not started")
            except Abort:
                while self.pending:
                    try:
                        self.settle(block=True)
                    except Abort:
                        pass
                raise

    def submit(self, pool, job, attempt_no):
        attempt = secrets.token_hex(8)
        self.record("reserve", job, attempt, reserve_usd=usd(job.reserve))
        self.in_flight += job.reserve
        # The canary goes to the service only: anything the driver writes is scanned for it.
        payload = {"scenario": job.scenario, "model": job.model, "max_tokens": job.max_tokens,
                   "max_turns": job.max_turns, "seq": job.seq,
                   "canary": f"SPENDD-CANARY-{secrets.token_hex(8)}"}
        future = pool.submit(self.http, "POST", job.service, "/run", payload, job_timeout(job))
        self.pending[future] = (job, attempt, attempt_no)
        self.started += 1
        if self.started % PROGRESS_EVERY == 0:
            print(f"{self.run}: {self.started} requests started, ${money(self.spent)} counted", flush=True)

    def settle(self, block):
        if not self.pending:
            return
        done, _ = wait(self.pending, timeout=None if block else 0, return_when=FIRST_COMPLETED)
        for future in done:
            self.finish(future)

    def finish(self, future):
        job, attempt, attempt_no = self.pending.pop(future)
        self.in_flight -= job.reserve
        try:
            body = future.result()
            calls = body.get("calls") if isinstance(body, dict) else None
            if not isinstance(calls, list) or not calls or not all(isinstance(c, dict) for c in calls):
                raise CallFailed("malformed response")
            costs = [check_call(c, self.prices) for c in calls]
        except CallFailed as e:
            self.unconfirmed(job, attempt, str(e))
            self.failures_in_a_row += 1
            if self.failures_in_a_row >= MAX_CONSECUTIVE_FAILURES:
                raise Abort(f"{MAX_CONSECUTIVE_FAILURES} failures in a row, the last {job.label()}: {e}") from None
            if attempt_no == 1:
                print(f"{job.label()} failed ({e}); retrying once", flush=True)
                self.todo.appendleft((job, 2))
            else:
                print(f"{job.label()} failed again ({e}); giving up on it", flush=True)
                self.failed_jobs.add(job.seq)
            return
        except Abort as e:
            self.unconfirmed(job, attempt, str(e))
            raise Abort(f"{job.label()}: {e}") from None
        self.failures_in_a_row = 0
        for call, cost in zip(calls, costs):
            extra = {k: call[k] for k in ("aggregated", "n_calls") if k in call}
            self.record("call", job, attempt, model=call["model"], response_id=call.get("response_id"),
                        usage=call["usage"], cost_usd=usd(cost), echoed=call["echoed"], **extra)
            self.spent += cost
        total = sum(costs, Decimal(0))
        self.record("done", job, attempt, cost_usd=usd(total))
        # Recorded first, at the price of the model that answered, so the spend is counted.
        other = sorted({c["model"] for c in calls} - {job.model})
        if other:
            raise Abort(f"{job.label()} was answered by {', '.join(other)}")
        if total > job.reserve:
            raise Abort(f"{job.label()} cost ${usd(total)}, more than its reserve ${usd(job.reserve)}; "
                        "a bound in plan.yaml is wrong")
        turns = sum(c.get("n_calls", 1) for c in calls)
        if turns > job.max_turns:
            raise Abort(f"{job.label()} made {turns} provider calls with max_turns {job.max_turns}")

    def unconfirmed(self, job, attempt, error):
        self.record("unconfirmed", job, attempt, reserve_usd=usd(job.reserve), error=error)
        self.spent += job.reserve


def summarize(ledger, run, cap, outcome, names):
    rows = {}
    # replies counts /run entries: an aggregated agent entry is several calls but one final reply.
    echo = {name: {"calls": 0, "replies": 0, "echoed": 0} for name in names}
    run_cost = unconfirmed = Decimal(0)
    for r in ledger.records:
        if r["run"] != run:
            continue
        if r["type"] == "unconfirmed":
            unconfirmed += Decimal(r["reserve_usd"])
        if r["type"] != "call":
            continue
        row = rows.setdefault((r["service"], r["model"]), {
            "service": r["service"], "model": r["model"], "calls": 0,
            "tokens": dict.fromkeys(USAGE_KEYS + ("thinking_tokens",), 0), "cost_usd": Decimal(0)})
        n = r.get("n_calls")
        n = n if type(n) is int and n > 0 else 1
        row["calls"] += n
        for k in row["tokens"]:
            v = r["usage"].get(k)
            row["tokens"][k] += v if type(v) is int else 0
        row["cost_usd"] += Decimal(r["cost_usd"])
        run_cost += Decimal(r["cost_usd"])
        counts = echo.setdefault(r["service"], {"calls": 0, "replies": 0, "echoed": 0})
        counts["calls"] += n
        counts["replies"] += 1
        counts["echoed"] += r.get("echoed") is True
    by = [{**row, "cost_usd": usd(row["cost_usd"])} for _, row in sorted(rows.items())]
    return {"run": run, "outcome": outcome, "by_service_model": by, "echo_by_service": echo,
            "run_cost_usd": usd(run_cost), "run_unconfirmed_usd": usd(unconfirmed),
            "ledger_spent_usd": usd(ledger.spent()), "cap_usd": usd(cap)}


def money(value):
    return f"{value.quantize(Decimal('0.0001'), ROUND_HALF_UP)}"


def print_dry_run(run, jobs, plan, spent, cap, refusal):
    groups = {(s["service"], s["model"]): [0, Decimal(0), Decimal(0)] for s in plan["scenarios"]}
    for job in jobs:
        g = groups[(job.service, job.model)]
        g[0] += 1
        g[1] += job.expected
        g[2] += job.reserve
    where = "" if run == "preflight" else f" (day multiplier {plan['day_multipliers'][int(run[3:])]})"
    print(f"{run}{where}: {len(jobs)} jobs to start, dry run, no request sent")
    print(f"{'service':<20} {'model':<18} {'jobs':>5} {'expected $':>11} {'worst $':>9}")
    for (service, model), (n, expected, worst) in groups.items():
        print(f"{service:<20} {model:<18} {n:>5} {money(expected):>11} {money(worst):>9}")
    expected = sum((g[1] for g in groups.values()), Decimal(0))
    worst = sum((g[2] for g in groups.values()), Decimal(0))
    print(f"{'total':<39} {len(jobs):>5} {money(expected):>11} {money(worst):>9}")
    print(f"ledger: ${money(spent)} counted so far (unconfirmed included), cap ${cap}")
    print(f"after this run: ${money(spent + expected)} expected, ${money(spent + worst)} worst case")
    if spent + worst > cap:
        print("worst case is over the cap: the run would stop at the first job that does not fit")
    if refusal:
        print(f"a real run would be refused: {refusal}")


def wait_healthy(names, http):
    deadline = time.monotonic() + HEALTHY_WITHIN_S
    for name in names:
        while True:
            try:
                body = http("GET", name, "/healthz")
                if isinstance(body, dict) and body.get("service") == name:
                    break
                raise CallFailed("healthz names another service")
            except CallFailed as e:
                if time.monotonic() > deadline:
                    raise Refused(f"{name} is not healthy: {e}") from None
                time.sleep(1)


def flush_all(names, http):
    ok = True
    for name in names:
        try:
            http("POST", name, "/flush", {})
        except CallFailed as e:
            print(f"flush {name} failed: {e}", file=sys.stderr)
            ok = False
    return ok


def cmd_selftest(plan, http):
    ok = True
    wait_healthy(services(plan), http)
    for name in services(plan):
        try:
            http("POST", name, "/selftest", {})
            http("POST", name, "/flush", {})
            print(f"{name}: selftest span sent and flushed")
        except CallFailed as e:
            print(f"{name}: {e}", file=sys.stderr)
            ok = False
    return 0 if ok else 1


def cmd_traffic(args, plan, http, now, env, work):
    if args.dry_run:
        return traffic(args, plan, http, now, env, work)
    # Taken before the ledger is read, so no other driver appends after; released on any exit.
    with lock(work):
        return traffic(args, plan, http, now, env, work)


def traffic(args, plan, http, now, env, work):
    run = "preflight" if args.command == "preflight" else f"day{args.day}"
    if run != "preflight" and args.day not in plan["day_multipliers"]:
        raise Refused(f"no day {args.day} in plan.yaml")
    cap = cap_from_env(env)
    ledger = Ledger(work / "ledger.jsonl")
    jobs = plan_jobs(plan, run)
    if run != "preflight":
        done = ledger.done_jobs(run)
        jobs = [j for j in jobs if j.key not in done]
    started_at = now()
    refusal = None
    try:
        check_ledger_kept(work)
        check_clock(started_at)
        if run != "preflight":
            check_day(ledger.records, run, started_at.date().isoformat())
            check_bill(work, args.day)
    except Refused as e:
        refusal = e
    if args.dry_run:
        print_dry_run(run, jobs, plan, ledger.spent(), cap, refusal)
        return 2 if refusal else 0
    if refusal:
        raise refusal
    ledger.create()  # so a summary is never written without a ledger beside it
    names = services(plan)
    wait_healthy(names, http)
    runner = Runner(run, plan["prices"], ledger, cap, http, now)
    print(f"{run}: {len(jobs)} jobs, ${money(runner.spent)} counted so far, cap ${cap}", flush=True)
    status = 0
    try:
        runner.execute(jobs)
        outcome = runner.stopped or "completed"
        if runner.stopped:
            status = PARTIAL
    except Abort as e:
        outcome = f"aborted: {e}"
        status = 1
    if runner.failed_jobs:
        outcome += f"; {len(runner.failed_jobs)} jobs failed twice"
        status = 1
    if not flush_all(names, http):
        status = 1
    (work / "out").mkdir(exist_ok=True)
    summary = summarize(ledger, run, cap, outcome, names)
    (work / "out" / f"{run}-summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    print(f"{run}: {outcome}")
    print(f"{run}: ${money(Decimal(summary['run_cost_usd']))} confirmed, "
          f"${money(Decimal(summary['run_unconfirmed_usd']))} unconfirmed; "
          f"ledger ${money(Decimal(summary['ledger_spent_usd']))} of ${cap}")
    echo = summary["echo_by_service"]
    print(f"{run}: echoed replies " + ", ".join(
        f"{name} {c['echoed']}/{c['replies']}" for name, c in echo.items()))
    if runner.stopped:
        print(f"{run}: partial ({runner.stopped}); see 'Partial runs' in lab/PLAN.md", file=sys.stderr)
    silent = [name for name, c in echo.items() if c["echoed"] == 0]
    if run == "preflight" and silent:
        print(f"preflight: no echoed reply from {', '.join(silent)}; the completion-side leak "
              "check proves nothing for them", file=sys.stderr)
        status = 1
    return status


def main(argv=None, *, http=http_json, now=utc_now, env=os.environ, work=WORK, plan_path=PLAN):
    parser = argparse.ArgumentParser(prog="python -m driver")
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("selftest", help="healthz, selftest span and flush on every service; free")
    pre = sub.add_parser("preflight", help="one call per scenario and model")
    pre.add_argument("--dry-run", action="store_true")
    day = sub.add_parser("run", help="one day of traffic")
    day.add_argument("--day", type=int, required=True)
    day.add_argument("--dry-run", action="store_true")
    args = parser.parse_args(argv)
    try:
        plan = load_plan(plan_path)
        if args.command == "selftest":
            return cmd_selftest(plan, http)
        return cmd_traffic(args, plan, http, now, env, Path(work))
    except Refused as e:
        print(f"refused: {e}", file=sys.stderr)
        return 2
    except Abort as e:
        print(f"aborted: {e}", file=sys.stderr)
        return 1
