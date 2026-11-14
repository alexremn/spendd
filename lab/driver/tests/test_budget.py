import json
from datetime import datetime, timezone
from decimal import Decimal
from pathlib import Path

import pytest

from driver.budget import (
    Abort,
    Ledger,
    Refused,
    call_cost,
    cap_from_env,
    check_call,
    check_clock,
    check_day,
    load_yaml,
    usd,
    worst_case,
)
from driver.run import load_plan

PLAN = load_plan()
HAIKU = PLAN["prices"]["claude-haiku-5-5"]
SONNET = PLAN["prices"]["claude-sonnet-5-5"]


def scenario(name, model):
    return next(s for s in PLAN["scenarios"] if s["scenario"] == name and s["model"] == model)


def usage(i=0, o=0, r=0, w=0, **extra):
    return {"input_tokens": i, "output_tokens": o, "cache_read_input_tokens": r,
            "cache_creation_input_tokens": w, **extra}


def test_plan_prices_equal_the_repo_price_table():
    repo = Path("/repo/internal/pricing/prices.yaml")
    assert repo.exists(), "mount the repo read-only at /repo"
    table = {m["model"]: m for m in load_yaml(repo)["models"] if m["provider"] == "anthropic"}
    for model, price in PLAN["prices"].items():
        for key in ("input", "output", "cache_read", "cache_write"):
            assert price[key] == table[model][key], (model, key)
            assert isinstance(price[key], (int, Decimal)), "prices must never be floats"


def test_cost_by_hand_with_cache_tokens():
    u = usage(i=1000, o=200, r=2000, w=3000)
    # 1000*0.10 + 200*0.50 + 2000*0.01 + 3000*0.125 = 595 per 1M
    assert call_cost(u, HAIKU) == Decimal("0.000595")
    # 1000*2 + 200*10 + 2000*0.10 + 3000*2.50 = 11700 per 1M
    assert call_cost(u, SONNET) == Decimal("0.0117")


def test_reserve_by_hand():
    # 2500 prompt at the 0.125 write price + 512 output at 0.50 = 312.5 + 256 = 568.5 per 1M
    assert worst_case(scenario("summarize", "claude-haiku-5-5"), HAIKU) == Decimal("0.0005685")
    # 5 turns: 5*6000 + 1600*(0+1+2+3+4) = 46000 input at 2.50, 5*1024 output at 10
    # = 115000 + 51200 = 166200 per 1M
    assert worst_case(scenario("research", "claude-sonnet-5-5"), SONNET) == Decimal("0.1662")
    # same tokens at Haiku prices: 46000*0.125 + 5120*0.50 = 8310 per 1M
    assert worst_case(scenario("research", "claude-haiku-5-5"), HAIKU) == Decimal("0.00831")


def test_reserve_equals_the_dearest_billing_of_the_bounds():
    s = scenario("research", "claude-sonnet-5-5")
    calls = [usage(o=s["max_tokens"], w=s["prompt_tokens"] + t * s["turn_growth_tokens"])
             for t in range(s["max_turns"])]
    assert sum(call_cost(c, SONNET) for c in calls) == worst_case(s, SONNET)
    # Billing the same tokens any cheaper way never exceeds the reserve.
    cheaper = [usage(i=c["cache_creation_input_tokens"], o=c["output_tokens"]) for c in calls]
    assert sum(call_cost(c, SONNET) for c in cheaper) < worst_case(s, SONNET)


def test_usd_is_fixed_point():
    assert usd(Decimal("1E-8")) == "0.00000001"


@pytest.mark.parametrize("raw,cap", [(None, "15"), ("", "15"), ("5", "5"), ("15", "15"), ("0", "0"), ("2.5", "2.5")])
def test_cap_from_env(raw, cap):
    env = {} if raw is None else {"LAB_BUDGET_USD": raw}
    assert cap_from_env(env) == Decimal(cap)


@pytest.mark.parametrize("raw", ["15.01", "100", "-1", "abc", "NaN", "Infinity"])
def test_cap_above_15_or_nonsense_is_an_error(raw):
    with pytest.raises(Refused):
        cap_from_env({"LAB_BUDGET_USD": raw})


@pytest.mark.parametrize("call", [
    {"model": "claude-haiku-5-5"},
    {"model": "claude-haiku-5-5", "usage": None},
    {"model": "claude-haiku-5-5", "usage": usage(i=-1)},
    {"model": "claude-haiku-5-5", "usage": usage(o=1.5)},
    {"model": "claude-haiku-5-5", "usage": usage(o=10.0)},
    {"model": "claude-haiku-5-5", "usage": usage(r=True)},
    {"model": "claude-haiku-5-5", "usage": usage(w=None)},
    {"model": "claude-haiku-5-5", "usage": {"input_tokens": 1, "output_tokens": 1}},
    {"model": "claude-haiku-5-5", "usage": usage(thinking_tokens=-3)},
    {"model": "claude-opus-5-5", "usage": usage(i=1), "echoed": True},
    {"model": "claude-haiku-5-5", "usage": usage(i=1)},
    {"model": "claude-haiku-5-5", "usage": usage(i=1), "echoed": None},
    {"model": "claude-haiku-5-5", "usage": usage(i=1), "echoed": "true"},
    {"model": "claude-haiku-5-5", "usage": usage(i=1), "echoed": 1},
    {"model": None, "usage": usage(i=1)},
])
def test_uncountable_call_aborts(call):
    with pytest.raises(Abort):
        check_call(call, PLAN["prices"])


def test_countable_call():
    assert check_call({"model": "claude-haiku-5-5", "usage": usage(i=10, thinking_tokens=None), "echoed": False},
                      PLAN["prices"]) == Decimal("0.000001")


def test_spent_counts_calls_unconfirmed_and_orphan_reserves(tmp_path):
    path = tmp_path / "ledger.jsonl"
    records = [
        {"type": "reserve", "attempt": "a", "reserve_usd": "0.5"},
        {"type": "call", "attempt": "a", "cost_usd": "0.1"},
        {"type": "call", "attempt": "a", "cost_usd": "0.05"},
        {"type": "done", "attempt": "a", "cost_usd": "0.15"},
        {"type": "reserve", "attempt": "b", "reserve_usd": "0.25"},
        {"type": "unconfirmed", "attempt": "b", "reserve_usd": "0.25"},
        {"type": "reserve", "attempt": "c", "reserve_usd": "0.125"},  # driver died here
    ]
    path.write_text("".join(json.dumps(r) + "\n" for r in records))
    assert Ledger(path).spent() == Decimal("0.525")


def test_damaged_ledger_refuses_to_guess(tmp_path):
    path = tmp_path / "ledger.jsonl"
    path.write_text('{"type": "done"}\n{"type": "ca')
    with pytest.raises(Abort):
        Ledger(path)


def test_append_is_durable_and_appends(tmp_path):
    path = tmp_path / "ledger.jsonl"
    Ledger(path).append({"type": "done", "attempt": "a"})
    Ledger(path).append({"type": "done", "attempt": "b"})
    assert [r["attempt"] for r in Ledger(path).records] == ["a", "b"]


def utc(text):
    return datetime.fromisoformat(text).replace(tzinfo=timezone.utc)


@pytest.mark.parametrize("ok", ["2026-11-14T00:00:00", "2026-11-14T12:00:00", "2026-11-14T23:14:59.999999"])
def test_clock_allows(ok):
    check_clock(utc(ok))


@pytest.mark.parametrize("late", ["2026-11-14T23:15:00", "2026-11-14T23:59:59"])
def test_clock_refuses_45_minutes_before_midnight(late):
    with pytest.raises(Refused):
        check_clock(utc(late))


def test_day_guard():
    records = [{"run": "preflight", "date": "2026-11-14"}, {"run": "day1", "date": "2026-11-14"}]
    check_day(records, "day1", "2026-11-14")  # same day, same date: continue
    check_day(records, "day2", "2026-11-15")
    with pytest.raises(Refused, match="day1 already ran on 2026-11-14"):
        check_day(records, "day2", "2026-11-14")
    with pytest.raises(Refused, match="cannot continue"):
        check_day(records, "day1", "2026-11-15")
    check_day([{"run": "preflight", "date": "2026-11-14"}], "day1", "2026-11-14")
