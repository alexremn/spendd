"""One poll of Anthropic's billing endpoints, compared with the lab's ledger (lab/PLAN.md).

Saves the responses under <work>/bill, appends to bill/polls.jsonl, and writes bill/day{n}.ok once
day n's UTC date is over, the ledger's tokens are in the bill, and every model's bill is within 20%
of the ledger; the driver waits for that file. A day that stops agreeing loses it again.
Never prints the key. Exit codes: 0 every day in the ledger agrees, 1 request or data error,
2 refused, 3 a day does not agree (yet).
"""

import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
from collections import defaultdict
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path

HOST = "https://api.anthropic.com"
COST = "/v1/organizations/analytics/cost"
USAGE = "/v1/organizations/analytics/usage"
LEGACY = "/v1/organizations/cost_report"
HEADERS = {"anthropic-version": "2023-06-01", "anthropic-beta": "analytics-usage-cost-2026-08-24"}
LIMIT = Decimal("0.20")
# Share of a model's ledger tokens the bill must have before its dollars mean anything. The bill's
# data_refreshed_at cannot say so: calls from before it were seen missing.
ARRIVED = Decimal("0.99")
CENTS = Decimal(100)
TOKEN_KINDS = ("input", "output", "cache read", "cache write")


class BillError(Exception):
    """A response that cannot be used."""


def get(path, params, key):
    url = f"{HOST}{path}?{urllib.parse.urlencode(params)}"
    request = urllib.request.Request(url, headers={**HEADERS, "x-api-key": key})
    try:
        with urllib.request.urlopen(request, timeout=60) as response:
            return json.load(response)
    except urllib.error.HTTPError as e:
        try:
            message = json.load(e)["error"]["message"]
        except (ValueError, KeyError, TypeError):
            message = e.reason
        raise BillError(f"{path}: HTTP {e.code}: {message}") from None
    except (OSError, ValueError) as e:
        raise BillError(f"{path}: {e}") from None


def fetch(get, path, params, key):
    """Every page as one response."""
    rows, page = [], []
    while True:
        body = get(path, params + page, key)
        rows += body["data"]
        if not body["has_more"]:
            return {"data": rows, "data_refreshed_at": body.get("data_refreshed_at")}
        if not body["next_page"]:
            raise BillError(f"{path}: more pages announced, but no cursor")
        page = [("page", body["next_page"])]


def midnight(day):
    return f"{day}T00:00:00Z"


def read_ledger(path):
    """(date, model) -> USD and tokens by kind, and run -> date, from the calls that returned usage."""
    usd, tokens, dates = defaultdict(Decimal), defaultdict(lambda: [0, 0, 0, 0]), {}
    with open(path, encoding="utf-8") as f:
        for r in map(json.loads, f):
            if r["type"] != "call":
                continue
            k, u = (r["date"], r["model"]), r["usage"]
            usd[k] += Decimal(r["cost_usd"])
            add(tokens[k], u["input_tokens"], u["output_tokens"], u["cache_read_input_tokens"], u["cache_creation_input_tokens"])
            dates[r["run"]] = r["date"]
    return usd, tokens, dates


def add(totals, *counts):
    for i, n in enumerate(counts):
        totals[i] += n


def read_cost(rows, days):
    """(date, model) -> billed USD. The lab's ledger can only be held against the lab's workspace."""
    usd, workspaces = defaultdict(Decimal), set()
    for r in rows:
        day, amount = r["starting_at"][:10], Decimal(r["cost"]["amount"]) / CENTS
        if day not in days:
            continue
        if r["cost"]["currency"] != "USD":
            raise BillError("the bill is not in USD")
        if amount:
            usd[day, r["group"]["model"] or "(no model)"] += amount
            workspaces.add(r["group"]["workspace_id"])
    if len(workspaces) > 1:
        raise BillError(f"{len(workspaces)} workspaces have spend on the lab's dates; the lab needs an organization "
                        "where only its own workspace is used on those dates")
    return usd


def read_usage(rows):
    tokens = defaultdict(lambda: [0, 0, 0, 0])
    for r in rows:
        u = r["usage"]
        add(tokens[r["starting_at"][:10], r["group"]["model"]], u["uncached_input_tokens"], u["output_tokens"],
            u["cache_read_input_tokens"], sum(u["cache_creation"].values()))
    return tokens


def token_gap(ledger, billed):
    gaps = [f"{kind} {b - a:+d}" for kind, a, b in zip(TOKEN_KINDS, ledger, billed) if a != b]
    return "tokens match" if not gaps else "billed tokens: " + ", ".join(gaps)


def compare(day, ledger, billed, ledger_tokens, billed_tokens):
    """Prints one line per model and returns why the day does not agree, or ""."""
    missing = off = False
    for model in sorted({m for d, m in [*ledger, *billed] if d == day}):
        k = (day, model)
        a, b = ledger.get(k, Decimal(0)), billed.get(k, Decimal(0))
        tokens, arrived = ledger_tokens.get(k, [0] * 4), billed_tokens.get(k, [0] * 4)
        missing = missing or sum(arrived) < ARRIVED * sum(tokens)
        off = off or abs(b - a) > LIMIT * a
        share = f"{(b - a) / a * 100:+.1f}%" if a else "not in the ledger"
        print(f"{day}  {model:<20} ledger ${a:.4f}  bill ${b:.4f}  {share}  {token_gap(tokens, arrived)}")
    if missing:
        return "its calls are not all in the bill yet, which can take 24 hours; poll again later"
    return "a model's bill is not within 20% of the ledger" if off else ""


def poll(work, key, get, now):
    ledger, ledger_tokens, dates = read_ledger(work / "ledger.jsonl")
    days = sorted(set(dates.values()))
    first, end = days[0], date.fromisoformat(days[-1]) + timedelta(days=1)
    out = work / "bill"
    out.mkdir(exist_ok=True)

    def save(name, path, params):
        body = fetch(get, path, params, key)
        (out / name).write_text(json.dumps(body, indent=1) + "\n", encoding="utf-8")
        return body

    span = [("starting_at", midnight(first)), ("ending_at", midnight(end)), ("time_bucket_width", "1d"), ("limit", "1000")]
    by_model = [("group_by[]", "model"), ("group_by[]", "workspace_id")]
    cost = save("analytics-cost.json", COST, span + by_model + [("group_by[]", "cost_type"), ("group_by[]", "token_type")])
    usage = save("analytics-usage.json", USAGE, span + by_model)
    billed, billed_tokens = read_cost(cost["data"], days), read_usage(usage["data"])
    # The legacy report has only whole UTC days that have ended, and refuses a range without one.
    legacy, legacy_end = {}, min(end, now.date())
    if legacy_end > date.fromisoformat(first):
        try:
            report = save("cost-report.json", LEGACY, [("starting_at", midnight(first)), ("ending_at", midnight(legacy_end)),
                                                       ("group_by[]", "description"), ("limit", "31")])
            legacy = {b["starting_at"][:10]: sum((Decimal(r["amount"]) for r in b["results"]), Decimal(0)) / CENTS
                      for b in report["data"]}
        except BillError as e:  # only a cross-check
            print(f"legacy report skipped: {e}", file=sys.stderr)

    totals = defaultdict(Decimal)
    for (day, _), amount in billed.items():
        totals[day] += amount
    with open(out / "polls.jsonl", "a", encoding="utf-8") as f:
        f.write(json.dumps({"ts": now.isoformat(), "data_refreshed_at": cost["data_refreshed_at"],
                            "billed_usd": {d: format(v, "f") for d, v in sorted(totals.items())}}) + "\n")

    print(f"bill data up to {cost['data_refreshed_at'] or '(none yet)'}")
    problem = {}
    for day in days:
        problem[day] = compare(day, ledger, billed, ledger_tokens, billed_tokens)
        if day in legacy:
            print(f"{day}  legacy cost_report ${legacy[day]:.4f}, analytics ${totals[day]:.4f}")
    for run, day in sorted(dates.items()):
        if not re.fullmatch(r"day[1-9][0-9]*", run):
            continue
        if not problem[day] and day >= now.date().isoformat():
            problem[day] = "its UTC date is not over"
        if problem[day]:
            (out / f"{run}.ok").unlink(missing_ok=True)
            print(f"{run}: no bill/{run}.ok: {problem[day]}")
        else:
            (out / f"{run}.ok").touch()
            print(f"{run}: every model within 20% of the ledger; wrote bill/{run}.ok")
    return 3 if any(problem.values()) else 0


def main(work, env, get=get, now=None):
    key = env.get("SPENDD_LAB_ADMIN_KEY", "")
    if not key:
        print("SPENDD_LAB_ADMIN_KEY is not set in lab/.env", file=sys.stderr)
        return 2
    if not (work / "ledger.jsonl").exists():
        print("no ledger: nothing has been spent yet", file=sys.stderr)
        return 2
    try:
        return poll(work, key, get, now or datetime.now(timezone.utc))
    except BillError as e:
        print(f"lab-bill: {e}", file=sys.stderr)
    except (KeyError, TypeError, AttributeError, ArithmeticError) as e:
        print(f"lab-bill: a response or the ledger has an unexpected shape: {type(e).__name__} {e}", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main(Path("/work"), os.environ))
