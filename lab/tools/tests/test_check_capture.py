from check_capture import main

SECRET = "the quarterly invoice for ACME"
KEY = "sk-ant-api03-DoNotPrintMeAbc123"


def test_finds_canary_and_key_without_printing_them(tmp_path, capsys):
    capture = tmp_path / "capture" / "day1"
    capture.mkdir(parents=True)
    (capture / "traces.jsonl").write_text(
        '{"ok": 1}\n'
        f'{{"attr": "{SECRET} SPENDD-CANARY-0a1b2c3d4e5f6071 more"}}\n'
        '{"reply": "done SPENDD-CANARY-0a1b2c3d4e5f6071-ECHO", "sys": "SPENDD-CANARY-STATIC-support-rag."}\n'
    )
    (tmp_path / "app.log").write_bytes(b"\xff\xfe binary\n" + f"auth {KEY}\n".encode())
    assert main([str(tmp_path / "capture"), str(tmp_path / "app.log")]) == 1
    out = capsys.readouterr()
    text = out.out + out.err
    assert "traces.jsonl:2: canary 0a1b2c3d4e5f6071\n" in text
    assert "traces.jsonl:3: canary 0a1b2c3d4e5f6071-ECHO" in text
    assert "traces.jsonl:3: canary STATIC-support-rag" in text
    assert "app.log:2: Anthropic key prefix" in text
    for leaked in ("SPENDD-CANARY-", SECRET, "ACME", "done", "sk-ant-", "DoNotPrintMe", "api03"):
        assert leaked not in text


def test_clean_files_pass(tmp_path):
    (tmp_path / "ledger.jsonl").write_text('{"type": "done"}\n')
    (tmp_path / "out").mkdir()
    (tmp_path / "out" / "day1-summary.json").write_text("{}\n")
    assert main([str(tmp_path / "ledger.jsonl"), str(tmp_path / "out")]) == 0


def test_missing_path_is_an_error(tmp_path):
    (tmp_path / "ok.txt").write_text("fine\n")
    assert main([str(tmp_path / "ok.txt"), str(tmp_path / "nope")]) == 2


def test_empty_capture_directory_is_an_error(tmp_path):
    (tmp_path / "capture" / "day1").mkdir(parents=True)
    assert main([str(tmp_path / "capture")]) == 2
    (tmp_path / "capture" / "day1" / "traces.jsonl").write_text("")
    assert main([str(tmp_path / "capture")]) == 2, "only empty files: nothing was scanned"


def test_no_arguments_is_an_error():
    assert main([]) == 2


def test_required_run_files_must_exist_and_be_non_empty(tmp_path, capsys):
    other = tmp_path / "capture" / "day1"
    other.mkdir(parents=True)
    (other / "traces.jsonl").write_text('{"ok": 1}\n')
    this = tmp_path / "capture" / "day2" / "traces.jsonl"
    log = tmp_path / "logs" / "day2.log"
    scan = [str(tmp_path / "capture")]
    # Other runs' files alone must not let this run's check pass.
    assert main(scan + ["--require", str(this), "--require", str(log)]) == 2
    this.parent.mkdir(parents=True)
    this.write_text("")
    log.parent.mkdir()
    log.write_text("collector-1  | started\n")
    assert main(scan + ["--require", str(this), "--require", str(log)]) == 2
    assert f"required but missing or empty: {this}" in capsys.readouterr().err
    this.write_text('{"resourceSpans": []}\n')
    assert main(scan + ["--require", str(this), "--require", str(log)]) == 0


def test_a_finding_outranks_a_problem(tmp_path):
    (tmp_path / "leak.log").write_text("x SPENDD-CANARY-0a1b2c3d4e5f6071\n")
    assert main([str(tmp_path / "leak.log"), str(tmp_path / "nope")]) == 1


def test_optional_paths_are_scanned_when_present_and_may_be_missing_or_empty(tmp_path):
    (tmp_path / "ledger.jsonl").write_text('{"type": "done"}\n')
    bill = tmp_path / "bill"
    scan = [str(tmp_path / "ledger.jsonl"), "--optional", str(bill)]
    assert main(scan) == 0, "missing"
    bill.mkdir()
    assert main(scan) == 0, "empty"
    (bill / "cost.json").write_text('{"note": "SPENDD-CANARY-0a1b2c3d4e5f6071"}\n')
    assert main(scan) == 1
