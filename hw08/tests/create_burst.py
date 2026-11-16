#!/usr/bin/env python3
"""Create-heavy burst for the partition key experiment.

N creates at concurrency C (default 3,000 at 100), nothing else. Run it
once with the API on ID_MODE=random and once on ID_MODE=counter. The SDK
retry/throttle counters from /debug/pool are read before and after, so
throttling that the SDK retried away still shows up.

    python3 tests/create_burst.py http://localhost:8082 out.json --label random
"""
import argparse
import json
import threading
import time
from datetime import datetime, timezone

from common import Client, emit, quantiles, stats


def burst(base, n, conc):
    lock, counter, recs = threading.Lock(), [0], []
    barrier = threading.Barrier(conc + 1)
    t0 = [0.0]

    def worker(i):
        c = Client(base)
        c.request("GET", "/health")
        local = []
        barrier.wait()
        while True:
            with lock:
                if counter[0] >= n:
                    break
                counter[0] += 1
            ms, st, raw = c.timed("POST", "/shopping-carts", {"customer_id": 1000 + i})
            cid = json.loads(raw)["shopping_cart_id"] if st == 201 else None
            local.append((ms, st, cid, time.perf_counter()))
        with lock:
            recs.extend(local)

    threads = [threading.Thread(target=worker, args=(i,)) for i in range(conc)]
    for t in threads:
        t.start()
    barrier.wait()
    t0[0] = time.perf_counter()
    for t in threads:
        t.join()
    return recs, time.perf_counter() - t0[0], t0[0]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("base_url")
    ap.add_argument("output")
    ap.add_argument("--label", required=True)
    ap.add_argument("--creates", type=int, default=3000)
    ap.add_argument("--concurrency", type=int, default=100)
    ap.add_argument("--warmup", type=int, default=200)
    ap.add_argument("--emit-stdout", action="store_true")
    args = ap.parse_args()

    admin = Client(args.base_url, timeout=30)
    burst(args.base_url, args.warmup, min(args.concurrency, 20))  # warm connections, not reported
    before = admin.json("GET", "/debug/pool")
    recs, wall, t0 = burst(args.base_url, args.creates, args.concurrency)
    after = admin.json("GET", "/debug/pool")

    ok = [r for r in recs if r[1] == 201]
    ids = sorted(r[2] for r in ok)
    per_sec = {}
    for r in recs:
        b = int(r[3] - t0)
        d = per_sec.setdefault(b, [0, 0.0])
        d[0] += 1
        d[1] += r[0]
    delta = lambda k: (after.get(k) or 0) - (before.get(k) or 0)
    result = {
        "label": args.label, "backend": after.get("backend"),
        "started_at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
        "creates": args.creates, "concurrency": args.concurrency, "wall_s": round(wall, 3),
        "throughput_creates_s": round(len(recs) / wall, 1),
        "success": len(ok), "errors": len(recs) - len(ok),
        "status_counts": {str(s): sum(1 for r in recs if r[1] == s) for s in sorted({r[1] for r in recs})},
        "latency_ms": stats([r[0] for r in recs]),
        "latency_ms_success_only": stats([r[0] for r in ok]),
        "quantiles": quantiles([r[0] for r in recs], 1.0),
        "sdk_retries": delta("sdk_retries"), "sdk_throttle_retries": delta("sdk_throttle_retries"),
        "api_cpu_seconds": round(delta("cpu_seconds"), 3),
        "api_cpu_util": round(delta("cpu_seconds") / wall, 3),
        "ids": {"unique": len(set(ids)) == len(ids), "min": ids[0] if ids else None, "max": ids[-1] if ids else None,
                "contiguous": bool(ids) and ids[-1] - ids[0] + 1 == len(ids)},
        "timeseries": [{"second": b, "creates": d[0], "mean_ms": round(d[1] / d[0], 3)} for b, d in sorted(per_sec.items())],
    }
    print(f"{args.label}: {result['throughput_creates_s']} creates/s errors={result['errors']} "
          f"p50={result['latency_ms']['p50']} p99={result['latency_ms']['p99']} "
          f"retries={result['sdk_retries']} throttles={result['sdk_throttle_retries']}", flush=True)
    emit(result, args.output, args.emit_stdout)


if __name__ == "__main__":
    main()
