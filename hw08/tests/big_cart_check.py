#!/usr/bin/env python3
"""Local-only check: does GET slow down when a cart holds 50 items?

For each base URL: build a 1-item cart and a 50-item cart, then time 200
GETs of each (after 20 warm-up GETs). Run against the docker-compose stack,
so absolute numbers are laptop numbers; only the 1-vs-50 ratio matters.

    python3 tests/big_cart_check.py out.json mysql=http://localhost:8081 dynamodb=http://localhost:8082
"""
import http.client
import json
import statistics
import sys
import time
from urllib.parse import urlparse


def main():
    out, targets = sys.argv[1], dict(a.split("=", 1) for a in sys.argv[2:])
    res = {}
    for name, base in targets.items():
        u = urlparse(base)
        c = http.client.HTTPConnection(u.hostname, u.port, timeout=10)

        def call(method, path, body=None):
            c.request(method, path, body=json.dumps(body) if body else None,
                      headers={"Content-Type": "application/json"} if body else {})
            r = c.getresponse()
            return r.status, r.read()

        carts = {}
        for n in (1, 50):
            _, raw = call("POST", "/shopping-carts", {"customer_id": 7})
            cid = json.loads(raw)["shopping_cart_id"]
            for p in range(1, n + 1):
                assert call("POST", f"/shopping-carts/{cid}/items", {"product_id": p, "quantity": 1})[0] == 204
            carts[n] = cid
        res[name] = {}
        for n, cid in carts.items():
            for _ in range(20):
                call("GET", f"/shopping-carts/{cid}")
            ms = []
            for _ in range(200):
                t = time.perf_counter()
                s, raw = call("GET", f"/shopping-carts/{cid}")
                ms.append((time.perf_counter() - t) * 1000)
                assert s == 200 and len(json.loads(raw)["items"]) == n
            res[name][f"{n}_items"] = {"median_ms": round(statistics.median(ms), 3),
                                       "p95_ms": round(sorted(ms)[189], 3), "response_bytes": len(raw)}
        print(name, res[name])
    json.dump({"note": "local docker-compose run, laptop numbers; compare 1 vs 50 items only", "results": res},
              open(out, "w"), indent=2)


if __name__ == "__main__":
    main()
