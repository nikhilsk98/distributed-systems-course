#!/usr/bin/env python3
"""Drives POST /debug/consistency-probe (DynamoDB only).

The write->read happens inside the service, so this script only picks the
settings and collects the results: for each kind (update, insert) and read
mode (eventual, strong) it runs N iterations.

    python3 tests/probe_test.py http://localhost:8082 out.json --iterations 3000
"""
import argparse
from datetime import datetime, timezone

from common import Client, emit


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("base_url")
    ap.add_argument("output")
    ap.add_argument("--iterations", type=int, default=3000)
    ap.add_argument("--kinds", default="update,insert")
    ap.add_argument("--emit-stdout", action="store_true")
    args = ap.parse_args()

    c = Client(args.base_url, timeout=900)
    out = {"started_at": datetime.now(timezone.utc).isoformat(timespec="seconds"), "runs": []}
    for kind in args.kinds.split(","):
        for consistent in (False, True):
            r = c.json("POST", "/debug/consistency-probe",
                       {"iterations": args.iterations, "consistent": consistent, "kind": kind,
                        "keys": 20, "poll_interval_us": 0, "max_wait_ms": 2000})
            print(f"{kind} consistent={consistent}: {r['stale']}/{r['iterations']} stale, "
                  f"max convergence {r['max_convergence_us']} us, errors {r['errors']}, "
                  f"read p50 {r['first_read_latency_us']['p50']} us", flush=True)
            out["runs"].append(r)
    emit(out, args.output, args.emit_stdout)


if __name__ == "__main__":
    main()
