import json

import reconcile

HAIKU, SONNET = "claude-haiku-5-5", "claude-sonnet-5-5"
DAY = "2026-12-18"


def call(service, model, usd, tokens=(100, 10, 0, 0), run="day1", date=DAY):
    return {"type": "call", "run": run, "date": date, "service": service, "model": model, "cost_usd": usd, "usage": dict(zip(
        ("input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"), tokens))}


def row(service, model, token_type, tokens, usd, day=DAY):
    return {"day": day, "service": service, "model": model, "token_type": token_type, "tokens": tokens, "cost_usd": usd}


def billed(model, usd, attributed, status="matched", day=DAY):
    return {"day": day, "provider": "anthropic", "model": model, "billed_usd": usd, "attributed_usd": attributed, "status": status}


def lab(tmp_path, ledger, modes, final=("day1",)):
    """A lab/.work with a ledger and, per mode, spendd's (analysis rows, bill rows, warnings)."""
    (tmp_path / "reconcile").mkdir()
    (tmp_path / "bill").mkdir()
    for run in final:
        (tmp_path / "bill" / f"{run}.ok").touch()
    (tmp_path / "ledger.jsonl").write_text("".join(json.dumps(r) + "\n" for r in ledger))
    for mode in reconcile.MODES:
        rows, bill, warnings = modes.get(mode, ([], [], []))
        (tmp_path / "reconcile" / f"{mode}-analysis.json").write_text(json.dumps({"rows": rows, "warnings": warnings}))
        (tmp_path / "reconcile" / f"{mode}-bill.json").write_text(json.dumps({"rows": bill, "warnings": warnings}))
    return tmp_path


def summary(work):
    return json.loads((work / "reconcile" / "summary.json").read_text())


EXACT = [row("batch", HAIKU, "input", 100, "0.6"), row("batch", HAIKU, "output", 7, "0.3"), row("batch", HAIKU, "reasoning", 3, "0.1")]


def test_matching_service_and_bill_pass(tmp_path, capsys):
    work = lab(tmp_path, [call("batch", HAIKU, "1.0")], {"spans": (EXACT, [billed(HAIKU, "1.0", "1.0")], [])})

    assert reconcile.main(work, work / "reconcile") == 0

    out = capsys.readouterr().out
    assert "+0.0%" in out
    assert "spans: within 10% of the bill for every model and day with a final bill" in out
    got = summary(work)["services"][0]
    assert got["service"] == "batch" and got["spans"] == {"usd": "1.0", "difference": "0.0000", "tokens": "tokens match"}


def test_rows_of_one_service_are_summed_by_token_kind(tmp_path):
    rows = [row("rag", HAIKU, "input", 60, "0.1"), row("rag", HAIKU, "input", 40, "0.1"), row("rag", HAIKU, "output", 10, "0.2"),
            row("rag", HAIKU, "cache_read", 30, "0.2"), row("rag", HAIKU, "cache_write", 15, "0.2"), row("rag", HAIKU, "cache_write_1h", 5, "0.2")]
    work = lab(tmp_path, [call("rag", HAIKU, "1.0", (100, 10, 30, 20))], {"spans": (rows, [], [])})
    reconcile.main(work, work / "reconcile")
    assert summary(work)["services"][0]["spans"] == {"usd": "1.0", "difference": "0.0000", "tokens": "tokens match"}


def test_offsetting_token_errors_are_marked(tmp_path, capsys):
    rows = [row("batch", HAIKU, "input", 90, "0.5"), row("batch", HAIKU, "output", 12, "0.5")]
    work = lab(tmp_path, [call("batch", HAIKU, "1.0")], {"spans": (rows, [], [])})
    reconcile.main(work, work / "reconcile")
    out = capsys.readouterr().out
    assert "+0.0%*" in out and "* tokens differ" in out


def test_a_service_that_cost_nothing_has_no_percentage(tmp_path):
    rows = [row("batch", HAIKU, "input", 0, "0")]
    work = lab(tmp_path, [call("batch", HAIKU, "0", (0, 0, 0, 0))], {"spans": (rows, [], [])})
    assert reconcile.main(work, work / "reconcile") == 0
    assert summary(work)["services"][0]["spans"]["difference"] is None


def test_an_unknown_token_type_is_an_error(tmp_path, capsys):
    work = lab(tmp_path, [call("batch", HAIKU, "1.0")], {"spans": ([row("batch", HAIKU, "audio", 1, "1")], [], [])})
    assert reconcile.main(work, work / "reconcile") == 1
    assert "unexpected shape" in capsys.readouterr().err


def test_gap_to_the_bill_is_named_with_spendds_warnings(tmp_path, capsys):
    rows = [row("chat", HAIKU, "input", 10, "0.1")]
    warning = 'service "chat": spans may be sampled'
    work = lab(tmp_path, [call("chat", HAIKU, "1.0")], {"auto": (rows, [billed(HAIKU, "1.0", "0.1", "under_attributed")], [warning])})

    assert reconcile.main(work, work / "reconcile") == 0

    out = capsys.readouterr().out
    assert f"auto: more than 10% off the bill for {DAY} {HAIKU} (-90.0%)" in out
    assert f"! {warning}" in out
    assert summary(work)["services"][0]["auto"]["tokens"] == "tokens: input -90, output -10"


def test_exactly_ten_percent_passes(tmp_path, capsys):
    work = lab(tmp_path, [call("chat", HAIKU, "1.0")], {"spans": ([], [billed(HAIKU, "1.0", "0.9")], [])})
    reconcile.main(work, work / "reconcile")
    assert "spans: within 10%" in capsys.readouterr().out


def test_a_billed_model_without_telemetry_fails(tmp_path, capsys):
    work = lab(tmp_path, [call("chat", SONNET, "1.0")], {"metrics": ([], [billed(SONNET, "1.0", "0", "no_telemetry")], [])})
    reconcile.main(work, work / "reconcile")
    out = capsys.readouterr().out
    assert f"metrics: more than 10% off the bill for {DAY} {SONNET} (-100.0%)" in out
    assert "none" in out


def test_nothing_billed_is_no_pass(tmp_path, capsys):
    work = lab(tmp_path, [call("chat", HAIKU, "1.0")], {"spans": ([], [billed(HAIKU, "0", "0.5", "not_billed")], [])})
    reconcile.main(work, work / "reconcile")
    out = capsys.readouterr().out
    assert f"spans: more than 10% off the bill for {DAY} {HAIKU} (nothing billed)" in out
    assert "auto: no final bill to compare" in out


def test_unpriced_tokens_and_a_service_outside_the_ledger_are_shown(tmp_path, capsys):
    rows = [row("gateway", HAIKU, "input", 100, None)]
    work = lab(tmp_path, [call("search", HAIKU, "1.0")], {"metrics": (rows, [], [])})

    assert reconcile.main(work, work / "reconcile") == 0

    gateway, search = summary(work)["services"]
    assert gateway["ledger_usd"] is None and gateway["metrics"]["unpriced_tokens"] == 100
    assert search["metrics"] is None
    assert "unpriced" in capsys.readouterr().out


def test_a_day_without_a_final_bill_does_not_count(tmp_path, capsys):
    ledger = [call("batch", HAIKU, "1.0"), call("batch", HAIKU, "1.0", run="preflight"),
              call("batch", HAIKU, "1.0", run="day2", date="2026-12-19")]
    bill = [billed(HAIKU, "1.0", "1.0"), billed(HAIKU, "1.0", "0.1", "under_attributed", day="2026-12-19")]
    work = lab(tmp_path, ledger, {"spans": ([], bill, []), "auto": ([], bill[1:], [])})

    reconcile.main(work, work / "reconcile")

    out = capsys.readouterr().out
    assert "-90.0%  under_attributed  (bill not final)" in out
    assert "spans: within 10% of the bill for every model and day with a final bill" in out
    assert "auto: no final bill to compare" in out
    assert [r["final"] for r in summary(work)["bill"]["spans"]] == [True, False]


def test_a_date_with_only_preflight_is_never_final(tmp_path):
    work = lab(tmp_path, [call("batch", HAIKU, "1.0", run="preflight")], {"spans": ([], [billed(HAIKU, "1.0", "1.0")], [])})
    reconcile.main(work, work / "reconcile")
    assert summary(work)["bill"]["spans"][0]["final"] is False


def test_unconfirmed_calls_are_counted(tmp_path, capsys):
    ledger = [call("batch", HAIKU, "1.0"), {"type": "unconfirmed", "run": "day1", "reserve_usd": "0.0004"}]
    work = lab(tmp_path, ledger, {})
    reconcile.main(work, work / "reconcile")
    assert "1 call may be billed but is not in the ledger's totals" in capsys.readouterr().out


def test_missing_output_is_an_error(tmp_path, capsys):
    work = lab(tmp_path, [call("batch", HAIKU, "1.0")], {})
    (work / "reconcile" / "metrics-analysis.json").unlink()
    assert reconcile.main(work, work / "reconcile") == 1
    assert "run it through make lab-reconcile" in capsys.readouterr().err


def test_output_of_an_unexpected_shape_is_an_error(tmp_path, capsys):
    work = lab(tmp_path, [call("batch", HAIKU, "1.0")], {})
    (work / "reconcile" / "auto-bill.json").write_text('{"rows": [{}]}')
    assert reconcile.main(work, work / "reconcile") == 1
    assert "unexpected shape" in capsys.readouterr().err
