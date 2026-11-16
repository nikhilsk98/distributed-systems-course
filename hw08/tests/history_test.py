#!/usr/bin/env python3
"""Customer history: GET /customers/{id}/shopping-carts.

1. Seed customers with 1, 10 and 50 carts.
2. Time 200 history calls per customer size (after 20 warm-up calls),
   plus 200 plain GET /shopping-carts/{id} calls as a baseline.
3. Read-after-create: create a cart for a fresh customer and immediately
   list that customer's carts, 300 times. MySQL reads its own index; the
   DynamoDB GSI is updated asynchronously, so the new cart can be missing.

    python3 tests/history_test.py http://localhost:8081 out.json --label mysql
"""
import argparse
import json
import random
import time
from datetime import datetime, timezone

from common import Client, emit, stats


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("base_url")
    ap.add_argument("output")
    ap.add_argument("--label", required=True)
    ap.add_argument("--calls", type=int, default=200)
    ap.add_argument("--visibility", type=int, default=300)
    ap.add_argument("--emit-stdout", action="store_true")
    args = ap.parse_args()

    c = Client(args.base_url)
    rng = random.Random(8)
    base_cust = rng.randint(2_000_000, 2_100_000_000)  # far from ids the other tests use
    sizes = {1: base_cust, 10: base_cust + 1, 50: base_cust + 2}
    seeded = {}
    for n, cust in sizes.items():
        seeded[n] = [c.json("POST", "/shopping-carts", {"customer_id": cust})["shopping_cart_id"] for _ in range(n)]
    time.sleep(2)  # let the GSI catch up before the latency part

    res = {"label": args.label, "started_at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
           "latency_ms": {}, "returned": {}, "order_ok": {}}
    for n, cust in sizes.items():
        path = f"/customers/{cust}/shopping-carts?limit=100"
        for _ in range(20):
            c.request("GET", path)
        ms, body = [], None
        for _ in range(args.calls):
            t, st, raw = c.timed("GET", path)
            assert st == 200, (st, raw[:200])
            ms.append(t)
            body = json.loads(raw)
        got = [x["shopping_cart_id"] for x in body["shopping_carts"]]
        res["latency_ms"][f"history_{n}_carts"] = stats(ms)
        res["returned"][f"history_{n}_carts"] = len(got)
        ts = [datetime.fromisoformat(x["created_at"]) for x in body["shopping_carts"]]
        res["order_ok"][f"history_{n}_carts"] = sorted(got) == sorted(seeded[n]) and ts == sorted(ts, reverse=True)
    # Baseline: single-cart GET on the same connection.
    cart = seeded[10][0]
    for _ in range(20):
        c.request("GET", f"/shopping-carts/{cart}")
    res["latency_ms"]["get_cart_baseline"] = stats([c.timed("GET", f"/shopping-carts/{cart}")[0] for _ in range(args.calls)])

    # Read-after-create visibility.
    missing, extra_polls, wait_ms = 0, [], []
    for i in range(args.visibility):
        cust = base_cust + 10 + i
        cid = c.json("POST", "/shopping-carts", {"customer_id": cust})["shopping_cart_id"]
        t0 = time.perf_counter()
        polls = 0
        while True:
            body = c.json("GET", f"/customers/{cust}/shopping-carts")
            if any(x["shopping_cart_id"] == cid for x in body["shopping_carts"]):
                break
            polls += 1
            if time.perf_counter() - t0 > 5:
                break
        if polls:
            missing += 1
            extra_polls.append(polls)
            wait_ms.append((time.perf_counter() - t0) * 1000)
    res["read_after_create"] = {"attempts": args.visibility, "missing_on_first_list": missing,
                                "missing_rate": round(missing / args.visibility, 4),
                                "extra_polls": stats(extra_polls) if extra_polls else None,
                                "time_until_visible_ms": stats(wait_ms) if wait_ms else None}
    print(json.dumps({k: res[k] for k in ("latency_ms", "returned", "order_ok", "read_after_create")}), flush=True)
    emit(res, args.output, args.emit_stdout)


if __name__ == "__main__":
    main()
