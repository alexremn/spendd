import io
import json
import urllib.error
from datetime import datetime, timezone
from decimal import Decimal

import pytest

import bill

KEY = "sk-ant-admin01-DoNotPrintMe"
HAIKU, SONNET = "claude-haiku-5-5", "claude-sonnet-5-5"
NEXT_DAY = datetime(2026, 12, 19, 8, 0, tzinfo=timezone.utc)
SAME_DAY = datetime(2026, 12, 18, 20, 0, tzinfo=timezone.utc)


def call(run, date, model, usd, tokens=100):
    return {"type": "call", "run": run, "date": date, "model": model, "cost_usd": usd, "usage": {
        "input_tokens": tokens, "output_tokens": 10, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}}


def cost_row(date, model, cents, workspace="wrkspc_lab", cost_type="tokens"):
    return {"starting_at": f"{date}T00:00:00Z",
            "group": {"model": model, "cost_type": cost_type, "token_type": "output_tokens", "workspace_id": workspace},
            "cost": {"currency": "USD", "amount": cents, "list_amount": cents, "requests": None}}


def usage_row(date, model, tokens, output=10):
    return {"starting_at": f"{date}T00:00:00Z", "group": {"model": model, "workspace_id": "wrkspc_lab"},
            "usage": {"uncached_input_tokens": tokens, "output_tokens": output, "cache_read_input_tokens": 0,
                      "cache_creation": {"ephemeral_5m_input_tokens": 0, "ephemeral_1h_input_tokens": 0}}}


class API:
    """Stands in for api.anthropic.com: one list of pages per endpoint. Unless given, usage has the
    100 tokens of one call() for every billed date and model, so that the bill has fully arrived."""

    def __init__(self, cost=(), usage=None, legacy=()):
        if usage is None:
            usage = [usage_row(d, m, 100) for d, m in sorted({(r["starting_at"][:10], r["group"]["model"] or "") for r in cost})]
        self.pages = {bill.COST: [list(cost)], bill.USAGE: [list(usage)], bill.LEGACY: [list(legacy)]}
        self.asked = []

    def __call__(self, path, params, key):
        assert key == KEY
        self.asked.append((path, params))
        pages = self.pages[path]
        at = int(dict(params).get("page", 0))
        more = at + 1 < len(pages)
        return {"data": pages[at], "has_more": more, "next_page": str(at + 1) if more else None,
                "data_refreshed_at": "2026-12-19T04:02:05Z"}


def lab(tmp_path, *records):
    (tmp_path / "ledger.jsonl").write_text("".join(json.dumps(r) + "\n" for r in records))
    return tmp_path


def poll(work, api, now=NEXT_DAY, key=KEY):
    return bill.main(work, {"SPENDD_LAB_ADMIN_KEY": key}, get=api, now=now)


def test_a_bill_that_agrees_opens_the_next_day(tmp_path, capsys):
    # Preflight shares day 1's date, and the bill cannot tell them apart: both count.
    work = lab(tmp_path, call("preflight", "2026-12-18", HAIKU, "0.04"), call("day1", "2026-12-18", HAIKU, "0.36"),
               call("day1", "2026-12-18", SONNET, "0.50"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.100000"), cost_row("2026-12-18", SONNET, "30.000000"),
                    cost_row("2026-12-18", SONNET, "20.000000")],
              usage=[usage_row("2026-12-18", HAIKU, 200, output=20), usage_row("2026-12-18", SONNET, 100)])
    assert poll(work, api) == 0
    assert (work / "bill" / "day1.ok").exists()
    out = capsys.readouterr().out
    assert "0.4010" in out and "0.5000" in out and out.count("tokens match") == 2


@pytest.mark.parametrize("cents", ["31.900000", "48.100000"])
def test_one_model_off_by_more_than_a_fifth_keeps_the_next_day_shut(tmp_path, cents):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"), call("day1", "2026-12-18", SONNET, "5.00"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, cents), cost_row("2026-12-18", SONNET, "500.000000")])
    assert poll(work, api) == 3
    assert not (work / "bill" / "day1.ok").exists()


@pytest.mark.parametrize("cents", ["32.000000", "48.000000"])
def test_exactly_a_fifth_off_is_within_the_limit(tmp_path, cents):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    assert poll(work, API(cost=[cost_row("2026-12-18", HAIKU, cents)])) == 0


def test_a_bill_that_has_not_arrived_is_waited_for(tmp_path, capsys):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    assert poll(work, API()) == 3
    assert not (work / "bill" / "day1.ok").exists()
    assert "day1: no bill/day1.ok" in capsys.readouterr().out


def test_a_wrong_price_cannot_hide_behind_calls_still_missing_from_the_bill(tmp_path, capsys):
    # Priced 10% too low in the ledger, with 10% of the tokens not in the bill yet: the dollars agree.
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40", tokens=1000))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "39.600000")], usage=[usage_row("2026-12-18", HAIKU, 900)])
    assert poll(work, api) == 3
    assert not (work / "bill" / "day1.ok").exists()
    assert "not all in the bill yet" in capsys.readouterr().out


def test_a_day_that_can_still_grow_does_not_open_the_next(tmp_path):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.000000")])
    assert poll(work, api, now=SAME_DAY) == 3
    assert not (work / "bill" / "day1.ok").exists()


def test_a_bill_that_stops_agreeing_shuts_the_next_day_again(tmp_path):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    assert poll(work, API(cost=[cost_row("2026-12-18", HAIKU, "40.000000")])) == 0
    assert poll(work, API(cost=[cost_row("2026-12-18", HAIKU, "60.000000")])) == 3
    assert not (work / "bill" / "day1.ok").exists()


def test_a_billed_model_the_ledger_never_called_keeps_the_next_day_shut(tmp_path):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.000000"), cost_row("2026-12-18", SONNET, "1.000000")])
    assert poll(work, api) == 3
    assert not (work / "bill" / "day1.ok").exists()


def test_cost_other_than_tokens_counts_as_billed(tmp_path):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.000000"), cost_row("2026-12-18", None, "9.000000", cost_type="web_search")])
    assert poll(work, api) == 3


def test_each_day_is_judged_alone(tmp_path):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"), call("day2", "2026-12-19", HAIKU, "0.24"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.000000"), cost_row("2026-12-19", HAIKU, "3.000000")])
    assert poll(work, api) == 3
    assert (work / "bill" / "day1.ok").exists() and not (work / "bill" / "day2.ok").exists()


def test_preflight_alone_opens_nothing(tmp_path):
    work = lab(tmp_path, call("preflight", "2026-12-18", HAIKU, "0.04"))
    assert poll(work, API(cost=[cost_row("2026-12-18", HAIKU, "4.000000")])) == 0
    assert not list((work / "bill").glob("*.ok"))


def test_spend_in_another_workspace_is_refused(tmp_path, capsys):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "20.000000"), cost_row("2026-12-18", HAIKU, "20.000000", workspace=None)])
    assert poll(work, api) == 1
    assert not (work / "bill" / "day1.ok").exists()
    assert "workspace" in capsys.readouterr().err


def test_another_workspace_on_a_date_between_the_labs_days_is_ignored(tmp_path):
    work = lab(tmp_path, call("day1", "2026-12-16", HAIKU, "0.40"), call("day2", "2026-12-18", HAIKU, "0.40"))
    api = API(cost=[cost_row("2026-12-16", HAIKU, "40.000000"), cost_row("2026-12-17", HAIKU, "90.000000", workspace="wrkspc_other"),
                    cost_row("2026-12-18", HAIKU, "40.000000")])
    assert poll(work, api) == 0


def test_every_page_is_read(tmp_path):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    api = API(usage=[usage_row("2026-12-18", HAIKU, 100)])
    api.pages[bill.COST] = [[cost_row("2026-12-18", HAIKU, "20.000000")], [cost_row("2026-12-18", HAIKU, "20.000000")]]
    assert poll(work, api) == 0


def test_token_gaps_are_named(tmp_path, capsys):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40", tokens=100))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.000000")], usage=[usage_row("2026-12-18", HAIKU, 130)])
    assert poll(work, api) == 0
    assert "input +30" in capsys.readouterr().out


def test_responses_and_a_poll_line_are_saved_without_the_key(tmp_path, capsys):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.000000")])
    poll(work, api)
    poll(work, api)
    polls = [json.loads(line) for line in (work / "bill" / "polls.jsonl").read_text().splitlines()]
    assert len(polls) == 2
    assert polls[0]["data_refreshed_at"] == "2026-12-19T04:02:05Z"
    assert Decimal(polls[0]["billed_usd"]["2026-12-18"]) == Decimal("0.4")
    assert json.loads((work / "bill" / "analytics-cost.json").read_text())["data"]
    saved = "".join(p.read_text() for p in (work / "bill").iterdir())
    text = capsys.readouterr()
    assert "sk-ant-" not in saved + text.out + text.err


def test_the_legacy_report_is_only_asked_for_ended_days(tmp_path):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.000000")])
    poll(work, api, now=SAME_DAY)
    assert bill.LEGACY not in [path for path, _ in api.asked]
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.000000")],
              legacy=[{"starting_at": "2026-12-18T00:00:00Z", "results": [{"amount": "40.0"}]}])
    poll(work, api, now=NEXT_DAY)
    asked = dict(next(params for path, params in api.asked if path == bill.LEGACY))
    assert asked["ending_at"] == "2026-12-19T00:00:00Z"


def test_the_legacy_report_is_compared_with_the_analytics_bill(tmp_path, capsys):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.000000")],
              legacy=[{"starting_at": "2026-12-18T00:00:00Z", "results": [{"amount": "15.5"}, {"amount": "20.0"}]}])
    poll(work, api)
    assert "legacy cost_report $0.3550" in capsys.readouterr().out


@pytest.mark.parametrize("key, ledger", [("", True), (KEY, False)])
def test_without_a_key_or_a_ledger_nothing_is_asked(tmp_path, key, ledger):
    if ledger:
        lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    api = API()
    assert poll(tmp_path, api, key=key) == 2
    assert api.asked == []


def test_a_failing_legacy_report_does_not_hold_the_gate(tmp_path, capsys):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    api = API(cost=[cost_row("2026-12-18", HAIKU, "40.000000")])

    def legacy_down(path, params, key):
        if path == bill.LEGACY:
            raise bill.BillError("HTTP 403: gone")
        return api(path, params, key)

    assert poll(work, legacy_down) == 0
    assert "HTTP 403" in capsys.readouterr().err


@pytest.mark.parametrize("body", [{}, {"data": [{}], "has_more": False}, {"data": [], "has_more": True, "next_page": None}])
def test_a_response_of_another_shape_is_an_error_not_a_crash(tmp_path, capsys, body):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))
    assert poll(work, lambda path, params, key: body) == 1
    assert "lab-bill:" in capsys.readouterr().err


def test_get_sends_the_key_and_repeated_parameters(monkeypatch):
    seen = []
    monkeypatch.setattr(bill.urllib.request, "urlopen", lambda request, timeout: seen.append(request) or io.BytesIO(b'{"data": []}'))
    assert bill.get(bill.COST, [("group_by[]", "model"), ("group_by[]", "cost_type")], KEY) == {"data": []}
    assert seen[0].full_url == "https://api.anthropic.com/v1/organizations/analytics/cost?group_by%5B%5D=model&group_by%5B%5D=cost_type"
    assert seen[0].get_header("X-api-key") == KEY


@pytest.mark.parametrize("body, said", [(b'{"error": {"message": "invalid x-api-key"}}', "invalid x-api-key"), (b"<html>", "Unauthorized")])
def test_get_reports_a_refusal_without_the_key(monkeypatch, body, said):
    def refuse(request, timeout):
        raise urllib.error.HTTPError(request.full_url, 401, "Unauthorized", request.headers, io.BytesIO(body))

    monkeypatch.setattr(bill.urllib.request, "urlopen", refuse)
    with pytest.raises(bill.BillError) as e:
        bill.get(bill.COST, [], KEY)
    assert "HTTP 401" in str(e.value) and said in str(e.value) and KEY not in str(e.value)


def test_a_failed_request_opens_nothing(tmp_path, capsys):
    work = lab(tmp_path, call("day1", "2026-12-18", HAIKU, "0.40"))

    def broken(path, params, key):
        raise bill.BillError("HTTP 401: invalid x-api-key")

    assert poll(work, broken) == 1
    assert not (work / "bill" / "day1.ok").exists()
    assert "HTTP 401" in capsys.readouterr().err
