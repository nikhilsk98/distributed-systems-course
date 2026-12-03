"""Ratio-weighted expected-latency model vs measurement.

E[latency] = (1 - w) * mean_read + w * mean_write, using the configuration's
mean read/write latency at that ratio. In a closed loop with 32 workers the
predicted throughput is 32 / E[latency]; comparing it with the measured
throughput checks the model. Also prints the analytic model using the
"ideal" per-op costs from the design (reads 0 or 50 ms, writes 0/400/1000).

Usage: python analysis/model.py results/aws > results/aws/model.md
"""
import csv
import glob
import json
import os
import sys

IDEAL = {"lf_w5r1": (0.3, 1006), "lf_w1r5": (51.6, 0.5), "lf_w3r3": (51.6, 403.5), "ll_w5r1": (0.3, 1006)}
NAMES = {"lf_w5r1": "LF W=5 R=1", "lf_w1r5": "LF W=1 R=5", "lf_w3r3": "LF W=3 R=3", "ll_w5r1": "Leaderless"}

rows = {}
for p in glob.glob(os.path.join(sys.argv[1], "l?_w?r?_wr*.json")):
    s = json.load(open(p))
    cfg = os.path.basename(p).rsplit("_wr", 1)[0]
    rows[(cfg, s["write_ratio"])] = s

# Measured throughput comes from summary.csv (written by plot.py: ops / 45 s
# measured window) so this table and the percentile table share one source.
thr = {(r["cfg"], int(r["write_pct"])): float(r["throughput"])
       for r in csv.DictReader(open(os.path.join(sys.argv[1], "summary.csv")))}

print("| W% | Config | ideal E[lat] ms | measured E[lat] ms | predicted ops/s (32/E) | measured ops/s |")
print("|---|---|---|---|---|---|")
for ratio in (0.01, 0.10, 0.50, 0.90):
    best = None
    for cfg in ("lf_w5r1", "lf_w1r5", "lf_w3r3", "ll_w5r1"):
        s = rows.get((cfg, ratio))
        if not s:
            continue
        r, w = IDEAL[cfg]
        ideal = (1 - ratio) * r + ratio * w
        meas = (1 - ratio) * s["read"]["mean_ms"] + ratio * s["write"]["mean_ms"]
        if cfg.startswith("lf") and (best is None or meas < best[1]):
            best = (cfg, meas)
        print(f"| {ratio*100:.0f} | {NAMES[cfg]} | {ideal:.1f} | {meas:.1f} | {32000/meas:.0f} | {thr[(cfg, round(ratio * 100))]:.0f} |")
    print(f"| {ratio*100:.0f} | **best LF: {NAMES[best[0]]}** | | | | |")
