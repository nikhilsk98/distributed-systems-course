#!/usr/bin/env python3
"""Read-after-write consistency tests for the cart API.

Three scenarios, each run twice: once with eventually consistent reads
(X-Consistent-Read: false) and once with strongly consistent reads
(X-Consistent-Read: true). Only DynamoDB looks at that header; MySQL is
always read-your-writes, so its run is the control group.

  a) create_then_get   create a cart, GET it immediately. Stale = 404.
  b) add_then_get      add 1 unit of a product, GET immediately.
                       Stale = quantity lower than what we know we wrote.
  c) concurrent        10 writer threads hit the same cart at once
                       (3 adds each) while a reader thread polls it.
                       Checks for lost updates (final total != 30) and
                       for reads that go backwards (total drops).

When a read is stale we keep polling (every ~5 ms, up to 2 s) and record
how long it took for the write to show up.

Usage:
    python3 tests/consistency_test.py http://HOST:8080 out.json --label dynamodb
"""
import argparse
import http.client
import json
import sys
import threading
import time
from datetime import datetime, timezone
from urllib.parse import urlparse

POLL_EVERY_S = 0.005
POLL_LIMIT_S = 2.0


class Client:
    def __init__(self, base_url):
        u = urlparse(base_url)
        self.host, self.port = u.hostname, u.port or 80
        self.conn = None

    def request(self, method, path, body=None, headers=None):
        payload = json.dumps(body).encode() if body is not None else None
        h = {"Content-Type": "application/json"} if payload else {}
        h.update(headers or {})
        for attempt in (1, 2):
            if self.conn is None:
                self.conn = http.client.HTTPConnection(self.host, self.port, timeout=10)
            try:
                self.conn.request(method, path, body=payload, headers=h)
                r = self.conn.getresponse()
                return r.status, r.read()
            except (http.client.HTTPException, OSError):
                self.conn.close()
                self.conn = None
                if attempt == 2:
                    return 0, b""

    def create(self, customer_id=1):
        s, raw = self.request("POST", "/shopping-carts", {"customer_id": customer_id})
        return json.loads(raw)["shopping_cart_id"] if s == 201 else None

    def add(self, cart_id, product_id, qty=1):
        s, _ = self.request("POST", f"/shopping-carts/{cart_id}/items", {"product_id": product_id, "quantity": qty})
        return s

    def get(self, cart_id, strong):
        s, raw = self.request("GET", f"/shopping-carts/{cart_id}",
                              headers={"X-Consistent-Read": "true" if strong else "false"})
        return s, (json.loads(raw) if s == 200 else None)


def qty_of(cart, product_id):
    for it in (cart or {}).get("items", []):
        if it["product_id"] == product_id:
            return it["quantity"]
    return 0


def total_qty(cart):
    return sum(it["quantity"] for it in (cart or {}).get("items", []))


def stats(delays_ms):
    if not delays_ms:
        return {"max_ms": None, "avg_ms": None}
    return {"max_ms": round(max(delays_ms), 2), "avg_ms": round(sum(delays_ms) / len(delays_ms), 2)}


def wait_until(check):
    """Poll until check() is True. Returns ms waited, or None on give-up."""
    start = time.perf_counter()
    while time.perf_counter() - start < POLL_LIMIT_S:
        time.sleep(POLL_EVERY_S)
        if check():
            return (time.perf_counter() - start) * 1000.0
    return None


def scenario_create_then_get(c, n, strong):
    stale, delays, never, errors, reqs = 0, [], 0, 0, 0
    for i in range(n):
        cid = c.create(customer_id=1000 + i)
        reqs += 1
        if cid is None:
            errors += 1
            continue
        s, _ = c.get(cid, strong)
        reqs += 1
        if s == 200:
            continue
        stale += 1
        polls = [0]

        def ok():
            polls[0] += 1
            return c.get(cid, strong)[0] == 200
        d = wait_until(ok)
        reqs += polls[0]
        if d is None:
            never += 1
        else:
            delays.append(d)
    return {"iterations": n, "stale_reads": stale, "stale_rate_pct": round(100.0 * stale / n, 2),
            "never_converged": never, "errors": errors, "requests": reqs, "time_to_consistent": stats(delays)}


def scenario_add_then_get(c, n, strong, carts=5):
    ids = [c.create(customer_id=2000 + k) for k in range(carts)]
    reqs = carts
    expected = {}
    stale, delays, never, errors = 0, [], 0, 0
    for i in range(n):
        cid = ids[i % carts]
        pid = (i // carts) % 3 + 1          # cycle a few products per cart
        if c.add(cid, pid, 1) != 204:
            errors += 1
            reqs += 1
            continue
        reqs += 1
        expected[(cid, pid)] = expected.get((cid, pid), 0) + 1
        want = expected[(cid, pid)]
        s, cart = c.get(cid, strong)
        reqs += 1
        if s == 200 and qty_of(cart, pid) >= want:
            continue
        stale += 1
        polls = [0]

        def ok():
            polls[0] += 1
            s2, cart2 = c.get(cid, strong)
            return s2 == 200 and qty_of(cart2, pid) >= want
        d = wait_until(ok)
        reqs += polls[0]
        if d is None:
            never += 1
        else:
            delays.append(d)
    return {"iterations": n, "stale_reads": stale, "stale_rate_pct": round(100.0 * stale / n, 2),
            "never_converged": never, "errors": errors, "requests": reqs, "time_to_consistent": stats(delays)}


def scenario_concurrent(base_url, rounds, strong, writers=10, adds_each=3, reader_reads=20):
    setup = Client(base_url)
    lost_rounds, lost_units, regressions, stale_final, reqs, errors = 0, 0, 0, 0, 0, 0
    final_delays = []
    for r in range(rounds):
        cid = setup.create(customer_id=3000 + r)
        reqs += 1
        barrier = threading.Barrier(writers + 1)
        failures = [0]
        lock = threading.Lock()

        def writer(w):
            cl = Client(base_url)
            barrier.wait()
            for _ in range(adds_each):
                if cl.add(cid, w % 3 + 1, 1) != 204:
                    with lock:
                        failures[0] += 1

        seen = []

        def reader():
            cl = Client(base_url)
            barrier.wait()
            for _ in range(reader_reads):
                s, cart = cl.get(cid, strong)
                if s == 200:
                    seen.append(total_qty(cart))

        threads = [threading.Thread(target=writer, args=(w,)) for w in range(writers)]
        threads.append(threading.Thread(target=reader))
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        reqs += writers * adds_each + reader_reads
        errors += failures[0]
        # A read that shows a smaller total than an earlier read went "back in time".
        regressions += sum(1 for a, b in zip(seen, seen[1:]) if b < a)

        expected = writers * adds_each - failures[0]
        # Immediately after all writers returned: does a read show everything?
        _, cart = setup.get(cid, strong)
        reqs += 1
        if total_qty(cart) < expected:
            stale_final += 1
            polls = [0]

            def ok():
                polls[0] += 1
                return total_qty(setup.get(cid, strong)[1]) >= expected
            d = wait_until(ok)
            reqs += polls[0]
            if d is not None:
                final_delays.append(d)
        # Ground truth with a strong read: were any updates lost?
        _, truth = setup.get(cid, True)
        reqs += 1
        got = total_qty(truth)
        if got != expected:
            lost_rounds += 1
            lost_units += expected - got
    return {"rounds": rounds, "writers_per_round": writers, "adds_per_writer": adds_each,
            "lost_update_rounds": lost_rounds, "lost_units": lost_units,
            "reader_regressions": regressions, "stale_final_reads": stale_final,
            "final_read_time_to_consistent": stats(final_delays), "errors": errors, "requests": reqs}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("base_url")
    ap.add_argument("output")
    ap.add_argument("--label", required=True)
    ap.add_argument("--iterations", type=int, default=100)
    ap.add_argument("--rounds", type=int, default=10)
    ap.add_argument("--emit-stdout", action="store_true")
    args = ap.parse_args()

    started = datetime.now(timezone.utc).isoformat(timespec="seconds")
    c = Client(args.base_url)
    out = {"backend": args.label, "started_at": started, "scenarios": {}}
    for name in ("create_then_get", "add_then_get", "concurrent"):
        out["scenarios"][name] = {}
        for mode, strong in (("eventual", False), ("strong", True)):
            t = time.perf_counter()
            if name == "create_then_get":
                res = scenario_create_then_get(c, args.iterations, strong)
            elif name == "add_then_get":
                res = scenario_add_then_get(c, args.iterations, strong)
            else:
                res = scenario_concurrent(args.base_url, args.rounds, strong)
            res["seconds"] = round(time.perf_counter() - t, 2)
            out["scenarios"][name][mode] = res
            print(f"{args.label} {name} {mode}: {json.dumps(res)}", file=sys.stderr, flush=True)
    out["finished_at"] = datetime.now(timezone.utc).isoformat(timespec="seconds")
    out["total_requests"] = sum(m["requests"] for s in out["scenarios"].values() for m in s.values())
    with open(args.output, "w") as f:
        json.dump(out, f, indent=2)
    if args.emit_stdout:
        print("CONSISTENCY " + json.dumps(out), flush=True)


if __name__ == "__main__":
    main()
