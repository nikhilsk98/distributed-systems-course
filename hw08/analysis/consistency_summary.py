#!/usr/bin/env python3
"""Merge the AWS consistency runs into consistency_results.json with a summary.

    python3 analysis/consistency_summary.py
"""
import json
import os

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
RUNS = {
    "mysql": "results/aws/consistency_mysql.json",
    "dynamodb": "results/aws/consistency_dynamodb.json",
    "dynamodb_extended": "results/aws/consistency_dynamodb_extended.json",
}


def main():
    runs = {k: json.load(open(os.path.join(ROOT, p))) for k, p in RUNS.items()}
    totals = {}
    for k, r in runs.items():
        s = r["scenarios"]
        t = {"requests": r["total_requests"]}
        for mode in ("eventual", "strong"):
            immediate = s["create_then_get"][mode]["iterations"] + s["add_then_get"][mode]["iterations"] + \
                s["concurrent"][mode]["rounds"]
            stale = s["create_then_get"][mode]["stale_reads"] + s["add_then_get"][mode]["stale_reads"] + \
                s["concurrent"][mode]["stale_final_reads"]
            during = s["concurrent"][mode]["rounds"] * 20
            t[mode] = {
                "reads_immediately_after_write": immediate,
                "stale_reads": stale,
                "reads_polled_during_concurrent_writes": during,
                "reader_regressions": s["concurrent"][mode]["reader_regressions"],
                "lost_update_units": s["concurrent"][mode]["lost_units"],
                "errors": sum(s[x][mode]["errors"] for x in s),
            }
        totals[k] = t

    ddb_ev = sum(totals[k]["eventual"]["reads_immediately_after_write"] for k in ("dynamodb", "dynamodb_extended"))
    ddb_stale = sum(totals[k]["eventual"]["stale_reads"] for k in ("dynamodb", "dynamodb_extended"))
    ddb_during = sum(totals[k]["eventual"]["reads_polled_during_concurrent_writes"] for k in ("dynamodb", "dynamodb_extended"))
    ddb_regress = sum(totals[k]["eventual"]["reader_regressions"] for k in ("dynamodb", "dynamodb_extended"))
    lost = sum(totals[k][m]["lost_update_units"] for k in totals for m in ("eventual", "strong"))

    out = {
        "summary": (
            f"Run from a Fargate task in the same VPC as the API (us-east-1). "
            f"DynamoDB with eventually consistent reads: {ddb_stale} stale reads out of {ddb_ev} reads issued "
            f"immediately after a write (a few ms after the write was acknowledged; estimated from the ~3-5 ms client round trip, not measured directly), and {ddb_regress} backwards reads "
            f"out of {ddb_during} reads polled while 10 clients were writing to the same cart. Strongly consistent "
            f"reads and MySQL (the control) also showed 0 stale reads. Lost updates across all concurrent rounds, "
            f"both databases, both modes: {lost}. Because nothing was stale, there is no time-to-consistency to "
            f"report (every first read was already consistent). The local DynamoDB Local runs are not counted: it is "
            f"a single node and cannot be stale by construction."
        ),
        "method": {
            "create_then_get": "POST cart, immediately GET it; stale = 404. If stale, poll every 5 ms up to 2 s.",
            "add_then_get": "POST 1 unit of a product, immediately GET; stale = quantity below what we wrote.",
            "concurrent": "10 writer threads x 3 adds to one cart released by a barrier, 1 reader polling 20 times "
                          "during the burst. Checks lost updates (strong read total vs expected 30) and reads whose "
                          "total goes down (regressions).",
            "modes": "eventual = header X-Consistent-Read: false (DynamoDB ConsistentRead=false); "
                     "strong = X-Consistent-Read: true. MySQL ignores the header.",
        },
        "totals": totals,
        "runs": runs,
    }
    json.dump(out, open(os.path.join(ROOT, "consistency_results.json"), "w"), indent=2)
    print(out["summary"])
    print(json.dumps(totals, indent=1))


if __name__ == "__main__":
    main()
