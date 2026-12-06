"""Fail if any file under the given paths holds a lab canary or an Anthropic key prefix.

Prints file, line and canary id only: never the line, never anything shaped like a key.
Exit codes: 0 clean, 1 found something (even if something else was wrong too), 2 nothing to scan
or unreadable.
"""

import argparse
import re
import sys
from pathlib import Path

# The id is what follows the prefix, in the shape the services accept (lab/services/common/shell.py),
# so suffixes such as -ECHO or -ARG show which part of a call leaked.
CANARY = re.compile(rb"SPENDD-CANARY-([A-Za-z0-9-]{0,100})")
KEY = b"sk-ant-"


def files(root):
    return [root] if root.is_file() else sorted(p for p in root.rglob("*") if p.is_file())


def label(canary_id):
    if b"sk-ant" in canary_id:
        return "(withheld)"
    return canary_id.decode() or "(no id)"


def scan(path):
    """Yields (line number, finding) for one file, streamed line by line."""
    with open(path, "rb") as f:
        for n, line in enumerate(f, 1):
            for canary_id in dict.fromkeys(CANARY.findall(line)):
                yield n, f"canary {label(canary_id)}"
            if KEY in line:
                yield n, "Anthropic key prefix"


def main(argv):
    parser = argparse.ArgumentParser(prog="check_capture.py")
    parser.add_argument("paths", nargs="+", help="files or directories to scan, recursively")
    parser.add_argument("--require", action="append", default=[], metavar="FILE",
                        help="must exist and be non-empty, so a run's own output cannot be missing")
    parser.add_argument("--optional", action="append", default=[], metavar="PATH",
                        help="scanned like the paths, but may be missing or empty")
    try:
        args = parser.parse_args(argv)
    except SystemExit:
        return 2
    findings = 0
    problems = 0
    scanned = 0
    for required in map(Path, args.require):
        if not required.is_file() or required.stat().st_size == 0:
            print(f"required but missing or empty: {required}", file=sys.stderr)
            problems += 1
    optional = set(args.optional)
    for arg in args.paths + args.optional:
        root = Path(arg)
        if not root.exists():
            if arg not in optional:
                print(f"missing: {root}", file=sys.stderr)
                problems += 1
            continue
        size = 0
        for path in files(root):
            try:
                for n, finding in scan(path):
                    print(f"{path}:{n}: {finding}")
                    findings += 1
                size += path.stat().st_size
                scanned += 1
            except OSError as e:
                print(f"unreadable: {path} ({type(e).__name__})", file=sys.stderr)
                problems += 1
        if size == 0 and arg not in optional:
            print(f"nothing to scan under {root}", file=sys.stderr)
            problems += 1
    print(f"scanned {scanned} files: {findings} findings, {problems} problems")
    if findings:
        return 1
    return 2 if problems else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
