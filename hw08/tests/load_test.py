#!/usr/bin/env python3
"""150-operation shopping cart load test (50 create, 50 add, 50 get).

The exact same script and parameters are used for every backend:

    python3 tests/load_test.py http://HOST:8080 mysql_test_results.json
    python3 tests/load_test.py http://HOST:8080 dynamodb_test_results.json

Flow: 50 shopping sessions run one after another. Each session creates a
cart, adds one product to that cart, then reads the cart back. So the
add_items and get_cart calls always target carts created in this run.

Only the standard library is used, so the script runs unchanged on my
laptop or inside a plain python:3.12-slim container in the VPC.

--emit-stdout also prints every record as a "RESULT {...}" line. That's how
results get out of a one-off ECS task (via CloudWatch Logs).
"""
import argparse
import http.client
import json
import random
import sys
import time
from datetime import datetime, timezone
from urllib.parse import urlparse

SESSIONS = 50          # 50 x (create, add, get) = 150 operations
TIMEOUT_S = 10         # per request; worst case still far under 5 minutes


class Client:
    """One persistent keep-alive HTTP connection, reopened on error."""

    def __init__(self, base_url):
        u = urlparse(base_url)
        self.host, self.port = u.hostname, u.port or 80
        self.conn = None

    def request(self, method, path, body=None):
        payload = json.dumps(body).encode() if body is not None else None
        headers = {"Content-Type": "application/json"} if payload else {}
        for attempt in (1, 2):
            if self.conn is None:
                self.conn = http.client.HTTPConnection(self.host, self.port, timeout=TIMEOUT_S)
            try:
                self.conn.request(method, path, body=payload, headers=headers)
                resp = self.conn.getresponse()
                return resp.status, resp.read()
            except (http.client.HTTPException, OSError):
                # Stale keep-alive socket: reconnect once, then give up.
                self.conn.close()
                self.conn = None
                if attempt == 2:
                    raise


def now_iso():
    return datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def timed(client, method, path, body=None):
    ts = now_iso()
    start = time.perf_counter()
    try:
        status, raw = client.request(method, path, body)
    except Exception as exc:  # timeout / connection refused
        status, raw = 0, str(exc).encode()
    elapsed_ms = (time.perf_counter() - start) * 1000.0
    return ts, round(elapsed_ms, 3), status, raw


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("base_url")
    ap.add_argument("output")
    ap.add_argument("--seed", type=int, default=6650, help="same seed -> same payloads for every backend")
    ap.add_argument("--emit-stdout", action="store_true")
    args = ap.parse_args()

    rng = random.Random(args.seed)
    client = Client(args.base_url)
    results = []
    stale_reads = 0

    def record(op, ts, ms, status, ok):
        rec = {"operation": op, "response_time": ms, "success": ok, "status_code": status, "timestamp": ts}
        results.append(rec)
        if args.emit_stdout:
            print("RESULT " + json.dumps(rec), flush=True)

    t0 = time.perf_counter()
    for _ in range(SESSIONS):
        customer_id = rng.randint(1, 100_000)
        product_id = rng.randint(1, 10_000)
        quantity = rng.randint(1, 5)

        # 1) create_cart
        ts, ms, status, raw = timed(client, "POST", "/shopping-carts", {"customer_id": customer_id})
        cart_id = None
        if status == 201:
            try:
                cart_id = int(json.loads(raw)["shopping_cart_id"])
            except (ValueError, KeyError, TypeError):
                pass
        record("create_cart", ts, ms, status, cart_id is not None)

        # If create failed we still send the other two calls (against a
        # cart that can't exist) so the file always has 50/50/50 records.
        target = cart_id if cart_id is not None else 2147483647

        # 2) add_items
        ts, ms, status, raw = timed(client, "POST", f"/shopping-carts/{target}/items",
                                    {"product_id": product_id, "quantity": quantity})
        record("add_items", ts, ms, status, status == 204)

        # 3) get_cart: success = 200 and the right cart came back
        ts, ms, status, raw = timed(client, "GET", f"/shopping-carts/{target}")
        ok = False
        if status == 200:
            try:
                body = json.loads(raw)
                ok = body.get("shopping_cart_id") == target
                # Not a failure, but worth knowing: did we see our own write?
                if ok and {"product_id": product_id, "quantity": quantity} not in body.get("items", []):
                    stale_reads += 1
            except ValueError:
                ok = False
        record("get_cart", ts, ms, status, ok)

    wall = time.perf_counter() - t0
    with open(args.output, "w") as f:
        json.dump(results, f, indent=2)

    by_op = {}
    for r in results:
        d = by_op.setdefault(r["operation"], {"n": 0, "ok": 0, "ms": []})
        d["n"] += 1
        d["ok"] += r["success"]
        d["ms"].append(r["response_time"])
    summary = {
        "base_url": args.base_url,
        "total_operations": len(results),
        "wall_clock_seconds": round(wall, 2),
        "get_cart_missing_own_write": stale_reads,
        "per_operation": {op: {"count": d["n"], "success": d["ok"],
                               "avg_ms": round(sum(d["ms"]) / len(d["ms"]), 2)} for op, d in by_op.items()},
    }
    print("SUMMARY " + json.dumps(summary), file=sys.stderr if not args.emit_stdout else sys.stdout, flush=True)
    if wall > 300:
        print("WARNING: test took longer than 5 minutes", file=sys.stderr)


if __name__ == "__main__":
    main()
