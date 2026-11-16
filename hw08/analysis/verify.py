#!/usr/bin/env python3
"""Part 0: verify both result files and build combined_results.json.

Checks every record has exactly the five required fields with the right
types, and that each file has 150 operations split 50/50/50. Then merges
the two files (adding a "database" field) into combined_results.json,
re-reads that file and checks it too. Output goes to stdout,
screenshots/verification.txt and screenshots/verification.png.

    .venv/bin/python analysis/verify.py
"""
import json
import os
import sys
from collections import Counter
from datetime import datetime, timezone

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FIELDS = {"operation": str, "response_time": float, "success": bool, "status_code": int, "timestamp": str}
OPS = ("create_cart", "add_items", "get_cart")
SOURCES = {"mysql": "mysql_test_results.json", "dynamodb": "dynamodb_test_results.json"}

lines, problems = [], []


def say(s=""):
    lines.append(s)
    print(s)


def check_records(name, recs, extra=()):
    want = set(FIELDS) | set(extra)
    for i, r in enumerate(recs):
        if set(r) != want:
            problems.append(f"{name}[{i}] fields {sorted(r)}")
        for f, t in FIELDS.items():
            v = r.get(f)
            ok = isinstance(v, (int, float)) and not isinstance(v, bool) if t is float else isinstance(v, t)
            if t is int and isinstance(v, bool):
                ok = False
            if not ok:
                problems.append(f"{name}[{i}].{f} has type {type(v).__name__}")
        if r.get("operation") not in OPS:
            problems.append(f"{name}[{i}] unknown operation {r.get('operation')}")
        try:
            datetime.fromisoformat(r["timestamp"].replace("Z", "+00:00"))
        except Exception:
            problems.append(f"{name}[{i}] bad timestamp {r.get('timestamp')}")


def summarize(label, recs):
    c = Counter(r["operation"] for r in recs)
    ok = sum(r["success"] for r in recs)
    ts = sorted(r["timestamp"] for r in recs)
    split_ok = len(recs) == 150 and all(c[o] == 50 for o in OPS)
    say(f"  {label:<28} total={len(recs):>3}  create_cart={c['create_cart']:>2}  add_items={c['add_items']:>2}  "
        f"get_cart={c['get_cart']:>2}  success={ok:>3}/{len(recs)}  [{'OK' if split_ok else 'MISMATCH'}]")
    say(f"  {'':<28} first={ts[0]}  last={ts[-1]}")
    if not split_ok:
        problems.append(f"{label}: expected 150 = 50/50/50, got {dict(c)}")


def main():
    say("HW8 STEP III - Part 0: pre-analysis data verification")
    say(f"run at {datetime.now(timezone.utc).isoformat(timespec='seconds')}")
    say("")
    say("Source files:")
    combined = []
    for db, fname in SOURCES.items():
        recs = json.load(open(os.path.join(ROOT, fname)))
        check_records(fname, recs)
        summarize(fname, recs)
        combined += [{"database": db, **r} for r in recs]

    out = os.path.join(ROOT, "combined_results.json")
    with open(out, "w") as f:
        json.dump(combined, f, indent=2)

    say("")
    say("combined_results.json (re-read from disk):")
    combined = json.load(open(out))
    check_records("combined_results.json", combined, extra=("database",))
    say(f"  {'all records':<28} total={len(combined)}")
    for db in SOURCES:
        summarize(f"database == {db}", [r for r in combined if r["database"] == db])
    say("")
    say(f"Field check: every record has exactly {', '.join(FIELDS)} (+ database in combined)")
    if problems:
        say("PROBLEMS:")
        for p in problems:
            say("  - " + p)
        verdict = "FAILED"
    else:
        verdict = "PASSED - both datasets have 150 operations (50/50/50) and identical schemas"
    say(f"Verification {verdict}")

    shots = os.path.join(ROOT, "screenshots")
    os.makedirs(shots, exist_ok=True)
    with open(os.path.join(shots, "verification.txt"), "w") as f:
        f.write("$ python analysis/verify.py\n" + "\n".join(lines) + "\n")

    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt
    text = "$ python analysis/verify.py\n" + "\n".join(lines)
    fig = plt.figure(figsize=(12.5, 0.24 * (len(lines) + 2) + 0.4))
    fig.patch.set_facecolor("#1e1e1e")
    fig.text(0.012, 0.98, text, family="monospace", fontsize=9, color="#e6e6e6", va="top", ha="left")
    fig.savefig(os.path.join(shots, "verification.png"), dpi=150, facecolor=fig.get_facecolor())
    sys.exit(1 if problems else 0)


if __name__ == "__main__":
    main()
