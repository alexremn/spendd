"""Compares spendd's output with the lab's ledger and Anthropic's bill (lab/PLAN.md).

`make lab-reconcile` runs spendd once per counting mode over every run in the ledger and saves
<mode>-analysis.json and <mode>-bill.json in a new directory under <work>/reconcile; this gets that
directory, prints both comparisons and writes summary.json into it. Exit codes: 0 compared, whatever the outcome;
1 an input is missing or unreadable.
"""

import json
import sys
from collections import defaultdict
from decimal import Decimal
from pathlib import Path

from bill import add, token_gap

MODES = ("spans", "metrics", "auto")
# The pass mark of docs/design/spike-result.md, per model and day against the bill.
PASS = Decimal("0.10")
# spendd's token types in the order of bill.TOKEN_KINDS. The API counts reasoning as output.
KIND = {"input": 0, "output": 1, "reasoning": 1, "cache_read": 2, "cache_write": 3, "cache_write_1h": 3}


def read_ledger(path):
    """(date, service, model) -> USD and tokens by kind, date -> runs, and the number of unconfirmed calls."""
    usd, tokens, runs, unconfirmed = defaultdict(Decimal), defaultdict(lambda: [0] * 4), defaultdict(set), 0
    with open(path, encoding="utf-8") as f:
        for r in map(json.loads, f):
            unconfirmed += r["type"] == "unconfirmed"
            if r["type"] != "call":
                continue
            k, u = (r["date"], r["service"], r["model"]), r["usage"]
            usd[k] += Decimal(r["cost_usd"])
            add(tokens[k], u["input_tokens"], u["output_tokens"], u["cache_read_input_tokens"], u["cache_creation_input_tokens"])
            runs[r["date"]].add(r["run"])
    return usd, tokens, runs, unconfirmed


def read_analysis(rows):
    """(date, service, model) -> priced USD, tokens by kind, unpriced tokens."""
    usd, tokens, unpriced = defaultdict(Decimal), defaultdict(lambda: [0] * 4), defaultdict(int)
    for r in rows:
        k = (r["day"], r["service"], r["model"])
        tokens[k][KIND[r["token_type"]]] += r["tokens"]
        if r["cost_usd"] is None:
            unpriced[k] += r["tokens"]
        else:
            usd[k] += Decimal(r["cost_usd"])
    return usd, tokens, unpriced


def difference(got, want):
    return (got - want) / want if want else None


def rounded(diff):
    return None if diff is None else f"{diff:.4f}"


def is_final(work, runs):
    """lab-bill writes bill/dayN.ok once the day's bill is complete; preflight alone gets none."""
    days = [r for r in runs if r.startswith("day")]
    return bool(days) and all((work / "bill" / f"{r}.ok").exists() for r in days)


def against_ledger(ledger, ledger_tokens, analyses):
    """One record per date, service and model, with each mode's figures or None."""
    records = []
    for k in sorted({*ledger, *(k for _, tokens, _ in analyses.values() for k in tokens)}):
        record = dict(zip(("date", "service", "model"), k), ledger_usd=str(ledger[k]) if k in ledger else None)
        for mode, (usd, tokens, unpriced) in analyses.items():
            if k not in tokens:
                record[mode] = None
                continue
            record[mode] = {"usd": str(usd.get(k, Decimal(0)))}
            if k in ledger:
                record[mode]["difference"] = rounded(difference(usd.get(k, Decimal(0)), ledger[k]))
                record[mode]["tokens"] = token_gap(ledger_tokens[k], tokens[k]).removeprefix("billed ")
            if unpriced.get(k):
                record[mode]["unpriced_tokens"] = unpriced[k]
        records.append(record)
    return records


def cell(figures):
    if figures is None:
        return "none"
    if "unpriced_tokens" in figures:
        return "unpriced"
    if figures.get("difference") is None:
        return f"${Decimal(figures['usd']):.4f}"
    return f"{Decimal(figures['difference']) * 100:+.1f}%" + ("" if figures["tokens"] == "tokens match" else "*")


def print_services(records):
    print("spendd against the ledger, by service (cost difference per counting mode)")
    print(f"{'DATE':<10}  {'SERVICE':<20} {'MODEL':<20} {'LEDGER':>8}" + "".join(f" {m.upper():>9}" for m in MODES))
    for r in records:
        ledger = f"${Decimal(r['ledger_usd']):.4f}" if r["ledger_usd"] else "none"
        print(f"{r['date']}  {r['service']:<20} {r['model']:<20} {ledger:>8}" + "".join(f" {cell(r[m]):>9}" for m in MODES))
    print("* tokens differ from the ledger; summary.json has the figures")


def against_bill(mode, doc, final):
    """Prints one mode's comparison with the bill and returns its records."""
    records, counted, off = [], 0, []
    print(f"\nspendd --count-from {mode} against the bill")
    for r in doc["rows"]:
        billed, attributed = Decimal(r["billed_usd"]), Decimal(r["attributed_usd"])
        diff = difference(attributed, billed)
        share = "nothing billed" if diff is None else f"{diff * 100:+.1f}%"
        passed = diff is not None and abs(diff) <= PASS
        print(f"{r['day']}  {r['model']:<20} bill ${billed:.4f}  spendd ${attributed:.4f}  {share}  {r['status']}{'' if r['day'] in final else '  (bill not final)'}")
        counted += r["day"] in final
        if not passed and r["day"] in final:
            off.append(f"{r['day']} {r['model']} ({share})")
        records.append({"date": r["day"], "model": r["model"], "billed_usd": str(billed), "attributed_usd": str(attributed),
                        "difference": rounded(diff), "status": r["status"], "passed": passed, "final": r["day"] in final})
    if off:
        print(f"{mode}: more than 10% off the bill for {', '.join(off)}")
    elif counted:
        print(f"{mode}: within 10% of the bill for every model and day with a final bill")
    else:
        print(f"{mode}: no final bill to compare")
    for w in doc["warnings"]:
        print(f"  ! {w}")
    return records


def compare(work, out):
    def load(name):
        return json.loads((out / name).read_text(encoding="utf-8"))

    ledger, ledger_tokens, runs, unconfirmed = read_ledger(work / "ledger.jsonl")
    services = against_ledger(ledger, ledger_tokens, {m: read_analysis(load(f"{m}-analysis.json")["rows"]) for m in MODES})
    print_services(services)
    final = {date for date, names in runs.items() if is_final(work, names)}
    bills = {m: load(f"{m}-bill.json") for m in MODES}
    summary = {"services": services, "bill": {m: against_bill(m, doc, final) for m, doc in bills.items()},
               "warnings": {m: doc["warnings"] for m, doc in bills.items()}}
    if unconfirmed:
        print(f"\n{unconfirmed} call{' may be billed but is' if unconfirmed == 1 else 's may be billed but are'} not in the ledger's totals")
    (out / "summary.json").write_text(json.dumps(summary, indent=1) + "\n", encoding="utf-8")


def main(work, out):
    try:
        compare(work, out)
        return 0
    except (OSError, json.JSONDecodeError) as e:
        print(f"lab-reconcile: {e}; run it through make lab-reconcile", file=sys.stderr)
    except (KeyError, TypeError, AttributeError, ArithmeticError) as e:
        print(f"lab-reconcile: the ledger or spendd's output has an unexpected shape: {type(e).__name__} {e}", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main(Path("/work"), Path(sys.argv[1])))
