#!/usr/bin/env python3
"""Concurrency ramp: 10, 25, 50, 100 concurrent shopping sessions.

One session = create a cart, add product 1, GET (1-item cart), add
products 2..50, GET (50-item cart). That's 53 calls per session.

Every level runs the same amount of work, 200 sessions (10,600 calls),
split over C worker threads, so the levels differ only in concurrency.
Each worker keeps its own keep-alive connection, like a browser tab.

While a level runs, a sampler thread polls GET /debug/pool every 200 ms
(db.Stats() for MySQL, goroutines/CPU/SDK retries for every backend).

Optional --pool-variants 10,40 re-runs the top level with the MySQL pool
resized to each value (POST /debug/pool), then puts it back to 20.

    python3 tests/ramp_test.py http://localhost:8081 out.json --label mysql
"""
import argparse
import json
import random
import threading
import time
from datetime import datetime, timezone

from common import Client, emit, quantiles, stats

ITEMS = 50
OPS = ("create", "add", "get_1", "get_50")


def run_session(client, rng, rec):
    ms, st, raw = client.timed("POST", "/shopping-carts", {"customer_id": rng.randint(1, 1_000_000)})
    rec("create", ms, st, st == 201)
    if st != 201:
        return
    cid = json.loads(raw)["shopping_cart_id"]
    for p in range(1, ITEMS + 1):
        ms, st, _ = client.timed("POST", f"/shopping-carts/{cid}/items", {"product_id": p, "quantity": 1})
        rec("add", ms, st, st == 204)
        if p in (1, ITEMS):
            ms, st, raw = client.timed("GET", f"/shopping-carts/{cid}")
            ok = st == 200 and len(json.loads(raw)["items"]) == p
            rec("get_1" if p == 1 else "get_50", ms, st, ok)


class Sampler(threading.Thread):
    def __init__(self, base, interval=0.2):
        super().__init__(daemon=True)
        self.client, self.interval, self.samples = Client(base, timeout=5), interval, []
        self.label, self.stop_flag = "idle", threading.Event()

    def run(self):
        t0 = time.perf_counter()
        while not self.stop_flag.is_set():
            try:
                s = self.client.json("GET", "/debug/pool")
                s["t"] = round(time.perf_counter() - t0, 3)
                s["phase"] = self.label
                self.samples.append(s)
            except Exception as exc:
                self.samples.append({"t": round(time.perf_counter() - t0, 3), "phase": self.label, "error": str(exc)})
            time.sleep(self.interval)


def run_level(base, conc, sessions, seed, sampler, phase):
    lock = threading.Lock()
    recs = []  # (op, ms, status, ok, t_end)
    per_worker = [sessions // conc + (1 if i < sessions % conc else 0) for i in range(conc)]
    barrier = threading.Barrier(conc + 1)
    t0 = [0.0]

    def worker(i):
        client, rng = Client(base), random.Random(seed * 1000 + i)
        client.request("GET", "/health")  # open the connection before the clock starts
        local = []
        rec = lambda op, ms, st, ok: local.append((op, ms, st, ok, time.perf_counter()))
        barrier.wait()
        for _ in range(per_worker[i]):
            run_session(client, rng, rec)
        with lock:
            recs.extend(local)

    threads = [threading.Thread(target=worker, args=(i,)) for i in range(conc)]
    for t in threads:
        t.start()
    sampler.label = phase
    cpu0 = time.process_time()
    barrier.wait()
    t0[0] = time.perf_counter()
    for t in threads:
        t.join()
    wall = time.perf_counter() - t0[0]
    cpu = time.process_time() - cpu0
    sampler.label = "idle"

    out = {"phase": phase, "concurrency": conc, "sessions": sessions, "wall_s": round(wall, 3),
           "total_ops": len(recs), "throughput_ops_s": round(len(recs) / wall, 1),
           "sessions_per_s": round(sessions / wall, 2),
           "runner_cpu_s": round(cpu, 2), "runner_cpu_util": round(cpu / wall, 3),
           "errors": sum(1 for r in recs if not r[3]),
           "status_counts": {}, "per_op": {}, "quantiles": {}, "timeseries": []}
    for r in recs:
        out["status_counts"][str(r[2])] = out["status_counts"].get(str(r[2]), 0) + 1
    for op in OPS:
        ms = [r[1] for r in recs if r[0] == op]
        out["per_op"][op] = stats(ms) | {"errors": sum(1 for r in recs if r[0] == op and not r[3])}
        out["quantiles"][op] = quantiles(ms, 1.0)
    # per-second throughput and mean latency (by completion time)
    buckets = {}
    for r in recs:
        b = int(r[4] - t0[0])
        d = buckets.setdefault(b, [0, 0.0, 0])
        d[0] += 1
        d[1] += r[1]
        d[2] += 0 if r[3] else 1
    out["timeseries"] = [{"second": b, "ops": d[0], "mean_ms": round(d[1] / d[0], 3), "errors": d[2]}
                         for b, d in sorted(buckets.items())]
    print(f"{phase}: c={conc} {out['throughput_ops_s']} ops/s errors={out['errors']} "
          + " ".join(f"{op}:p50={out['per_op'][op].get('p50')} p99={out['per_op'][op].get('p99')}" for op in OPS),
          flush=True)
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("base_url")
    ap.add_argument("output")
    ap.add_argument("--label", required=True)
    ap.add_argument("--levels", default="10,25,50,100")
    ap.add_argument("--sessions", type=int, default=200, help="sessions per level")
    ap.add_argument("--warmup-sessions", type=int, default=20)
    ap.add_argument("--pool-variants", default="", help="MySQL only: extra top-level runs at these pool sizes")
    ap.add_argument("--pause", type=float, default=3.0, help="seconds between levels so pool samples separate")
    ap.add_argument("--emit-stdout", action="store_true")
    args = ap.parse_args()

    base = args.base_url
    admin = Client(base, timeout=30)
    health = admin.json("GET", "/health")
    is_mysql = health.get("backend") == "mysql"
    result = {"label": args.label, "backend": health.get("backend"), "base_url": base,
              "started_at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
              "items_per_session": ITEMS, "calls_per_session": 3 + ITEMS, "levels": [], "pool_variants": [],
              "mysql_status": {}}
    if is_mysql:
        result["mysql_status"]["before"] = admin.json("GET", "/debug/mysql-status")

    sampler = Sampler(base)
    sampler.start()
    run_level(base, 10, args.warmup_sessions, 1, sampler, "warmup")  # not reported
    time.sleep(args.pause)
    levels = [int(x) for x in args.levels.split(",")]
    for i, c in enumerate(levels):
        result["levels"].append(run_level(base, c, args.sessions, 100 + i, sampler, f"c{c}"))
        time.sleep(args.pause)
    if is_mysql:
        result["mysql_status"]["after_ramp"] = admin.json("GET", "/debug/mysql-status")
    if is_mysql and args.pool_variants:
        top = levels[-1]
        for j, size in enumerate(int(x) for x in args.pool_variants.split(",")):
            admin.json("POST", "/debug/pool", {"max_open": size, "max_idle": max(1, size // 2)})
            time.sleep(1)
            lvl = run_level(base, top, args.sessions, 200 + j, sampler, f"c{top}_pool{size}")
            lvl["pool_max_open"] = size
            result["pool_variants"].append(lvl)
            time.sleep(args.pause)
            result["mysql_status"][f"after_pool{size}"] = admin.json("GET", "/debug/mysql-status")
        admin.json("POST", "/debug/pool", {"max_open": 20, "max_idle": 10})
    sampler.stop_flag.set()
    sampler.join(timeout=2)
    result["pool_samples"] = sampler.samples
    result["finished_at"] = datetime.now(timezone.utc).isoformat(timespec="seconds")
    emit(result, args.output, args.emit_stdout)


if __name__ == "__main__":
    main()
