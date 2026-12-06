"""Prices, cost, worst-case reserves, the ledger and the guards that keep the lab under its cap."""

import fcntl
import json
import os
import re
from datetime import datetime, timedelta
from decimal import Decimal, InvalidOperation

import yaml

CAP_USD = Decimal("15")
MILLION = Decimal(1_000_000)
USAGE_KEYS = ("input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens")
MIDNIGHT_MARGIN = timedelta(minutes=45)


class Abort(Exception):
    """Something cannot be counted, so nothing more may start."""


class Refused(Exception):
    """A guard refuses to start the command."""


class DecimalLoader(yaml.SafeLoader):
    """Reads YAML floats as Decimal, so prices never pass through binary floating point."""


DecimalLoader.add_constructor(
    "tag:yaml.org,2002:float", lambda loader, node: Decimal(loader.construct_scalar(node))
)


def load_yaml(path):
    with open(path, encoding="utf-8") as f:
        return yaml.load(f, Loader=DecimalLoader)


def cap_from_env(env):
    raw = env.get("LAB_BUDGET_USD", "")
    if raw == "":
        return CAP_USD
    try:
        cap = Decimal(raw)
    except InvalidOperation:
        raise Refused("LAB_BUDGET_USD is not a number") from None
    if not cap.is_finite() or cap < 0 or cap > CAP_USD:
        raise Refused(f"LAB_BUDGET_USD must be between 0 and {CAP_USD}")
    return cap


def usd(value):
    """Fixed-point text for the ledger; str() would turn small amounts into 1E-8."""
    return format(value, "f")


def call_cost(usage, price):
    """USD for one call. input_tokens excludes cache tokens, as the API reports it."""
    return (
        usage["input_tokens"] * price["input"]
        + usage["output_tokens"] * price["output"]
        + usage["cache_read_input_tokens"] * price["cache_read"]
        + usage["cache_creation_input_tokens"] * price["cache_write"]
    ) / MILLION


def worst_case(scenario, price):
    """The most a job can cost: every turn re-sends the prompt plus all growth so far, all of it
    billed the dearest way, and every turn writes max_tokens."""
    turns = scenario["max_turns"]
    growth = scenario.get("turn_growth_tokens", 0)
    prompt = turns * scenario["prompt_tokens"] + growth * turns * (turns - 1) // 2
    dearest_input = max(price["input"], price["cache_read"], price["cache_write"])
    return (prompt * dearest_input + scenario["max_tokens"] * turns * price["output"]) / MILLION


_MODEL = re.compile(r"[a-z0-9][a-z0-9._-]{0,63}")


def safe_model(value):
    """A model name fit to print; anything else is never echoed (it came from a response)."""
    return value if isinstance(value, str) and _MODEL.fullmatch(value) else "<unprintable>"


def check_call(call, prices):
    """Returns the cost of one entry of a /run response, or raises Abort if it cannot be counted."""
    usage = call.get("usage")
    if not isinstance(usage, dict):
        raise Abort("a call came back without usage")
    for key in USAGE_KEYS:
        value = usage.get(key)
        if type(value) is not int or value < 0:
            raise Abort(f"a call came back with a bad {key}")
    thinking = usage.get("thinking_tokens")
    if thinking is not None and (type(thinking) is not int or thinking < 0):
        raise Abort("a call came back with a bad thinking_tokens")
    model = call.get("model")
    if not isinstance(model, str) or model not in prices:
        raise Abort(f"a call named a model without a price: {safe_model(model)}")
    if not isinstance(call.get("response_id", ""), (str, type(None))):
        raise Abort("a call came back with a bad response_id")
    if type(call.get("aggregated", False)) is not bool:
        raise Abort("a call came back with a bad aggregated")
    if type(call.get("echoed")) is not bool:
        raise Abort("a call came back without a boolean echoed")
    n_calls = call.get("n_calls", 1)
    if type(n_calls) is not int or n_calls < 1:
        raise Abort("a call came back with a bad n_calls")
    return call_cost(usage, prices[model])


def lock(work):
    """One driver at a time: each one budgets as if it alone spends. Held until the process exits."""
    f = open(work / "driver.lock", "w")
    try:
        fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        f.close()
        raise Refused("another driver is running against this ledger") from None
    return f


class Ledger:
    """Append-only JSONL record of everything the lab ever started.

    Record types: reserve (written before a request goes out), call (one per provider call),
    done (the attempt's calls are all recorded), unconfirmed (the attempt failed and may have
    been billed). A reserve that never got a done or unconfirmed record belongs to a driver that
    died mid-request, so it counts as unconfirmed too.
    """

    def __init__(self, path):
        self.path = path
        self.records = []
        if not os.path.exists(path):
            return
        with open(path, encoding="utf-8") as f:
            for n, line in enumerate(f, 1):
                try:
                    self.records.append(json.loads(line))
                except json.JSONDecodeError:
                    raise Abort(f"{path} line {n} is not JSON; fix the ledger by hand") from None

    def create(self):
        """Makes the file exist, its directory entry synced too, so a crash cannot lose it."""
        if os.path.exists(self.path):
            return
        open(self.path, "a").close()
        fd = os.open(os.path.dirname(self.path) or ".", os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)

    def append(self, record):
        with open(self.path, "a", encoding="utf-8") as f:
            f.write(json.dumps(record, sort_keys=True) + "\n")
            f.flush()
            os.fsync(f.fileno())
        self.records.append(record)

    def spent(self):
        """USD that counts against the cap: confirmed calls plus every unconfirmed reserve."""
        total = Decimal(0)
        open_reserves = {}
        for r in self.records:
            kind = r["type"]
            if kind == "call":
                total += Decimal(r["cost_usd"])
            elif kind == "reserve":
                open_reserves[r["attempt"]] = Decimal(r["reserve_usd"])
            elif kind == "unconfirmed":
                total += Decimal(r["reserve_usd"])
                open_reserves.pop(r["attempt"], None)
            elif kind == "done":
                open_reserves.pop(r["attempt"], None)
            else:
                raise Abort(f"unknown ledger record type {kind!r}")
        return total + sum(open_reserves.values(), Decimal(0))

    def done_jobs(self, run):
        return {
            (r["job"], r["service"], r["scenario"], r["model"])
            for r in self.records
            if r["type"] == "done" and r["run"] == run
        }


def check_ledger_kept(work):
    """Without the ledger the cap would silently restart at zero, so a missing ledger next to
    earlier paid output stops everything. Self-test captures (LAB_RUN selftest*) are free."""
    if (work / "ledger.jsonl").exists():
        return
    capture, out = work / "capture", work / "out"
    earlier = [p for p in (capture.rglob("*") if capture.is_dir() else [])
               if p.is_file() and p.stat().st_size > 0
               and not p.relative_to(capture).parts[0].startswith("selftest")]
    earlier += [p for p in (out.rglob("*") if out.is_dir() else []) if p.is_file()]
    if earlier:
        raise Refused(f"ledger.jsonl is gone but earlier lab output exists ({earlier[0].relative_to(work)}); "
                      "spend can no longer be bounded, so nothing will start")


def check_clock(now):
    midnight = datetime.combine(now.date() + timedelta(days=1), datetime.min.time(), now.tzinfo)
    if midnight - now <= MIDNIGHT_MARGIN:
        raise Refused("within 45 minutes of UTC midnight")


def check_bill(work, day):
    """The price list is only checked by a bill, so day n waits for day n-1's (lab/PLAN.md)."""
    ok = work / "bill" / f"day{day - 1}.ok"
    if day > 1 and not ok.exists():
        raise Refused(f"bill/day{day - 1}.ok is missing: day {day} waits until the day {day - 1} bill is within 20% "
                      "of the ledger. lab-bill will write it after that comparison; until it exists, write it "
                      f"by hand once you have checked the bill: mkdir -p lab/.work/bill && touch lab/.work/bill/day{day - 1}.ok")


def check_day(records, run, today):
    """A day's traffic must sit on one UTC date, and no two days may share one."""
    for r in records:
        if not r["run"].startswith("day"):
            continue
        if r["run"] != run and r["date"] == today:
            raise Refused(f"{r['run']} already ran on {today} (UTC); {run} needs another date")
        if r["run"] == run and r["date"] != today:
            raise Refused(f"{run} already ran on {r['date']} (UTC); it cannot continue on {today}")
