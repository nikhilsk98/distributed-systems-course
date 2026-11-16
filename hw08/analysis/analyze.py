#!/usr/bin/env python3
"""STEP III analysis. Reads ONLY combined_results.json.

Computes avg / P50 / P95 / P99 / success rate overall and per operation for
each database, picks a winner per metric with its margin, writes
analysis/analysis_results.json and analysis/tables.md, and draws the charts
in screenshots/analysis/.

Percentiles use linear interpolation between closest ranks (the same as
numpy's default), so P99 of 150 samples sits between the 2nd-largest and
the largest value.

    .venv/bin/python analysis/analyze.py
"""
import json
import os
import random
from datetime import datetime

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DBS = ("mysql", "dynamodb")
NAMES = {"mysql": "MySQL (RDS)", "dynamodb": "DynamoDB"}
OPS = ("create_cart", "add_items", "get_cart")
OP_LABEL = {"create_cart": "CREATE_CART", "add_items": "ADD_ITEMS", "get_cart": "GET_CART"}
COLOR = {"mysql": "#2a78d6", "dynamodb": "#eb6834"}  # categorical slots 1, 2 (validated)
INK, MUTED, GRID = "#1f1f1f", "#6b6b6b", "#e4e4e0"


def pct(xs, p):
    s = sorted(xs)
    k = (len(s) - 1) * p / 100.0
    lo, hi = int(k), min(int(k) + 1, len(s) - 1)
    return s[lo] + (s[hi] - s[lo]) * (k - lo)


def stats(recs):
    ms = [r["response_time"] for r in recs]
    return {
        "count": len(recs),
        "avg_ms": sum(ms) / len(ms),
        "p50_ms": pct(ms, 50),
        "p95_ms": pct(ms, 95),
        "p99_ms": pct(ms, 99),
        "min_ms": min(ms),
        "max_ms": max(ms),
        "success_rate_pct": 100.0 * sum(r["success"] for r in recs) / len(recs),
    }


BOOT_N, BOOT_SEED = 10_000, 6650


def bootstrap_mean_diff(a, b, n=BOOT_N, seed=BOOT_SEED):
    """95% percentile-bootstrap CI for mean(a) - mean(b).

    The two runs are independent samples (different requests, different
    databases), so each one is resampled with replacement on its own.
    """
    rng = random.Random(seed)
    la, lb = len(a), len(b)
    diffs = []
    for _ in range(n):
        ma = sum(a[rng.randrange(la)] for _ in range(la)) / la
        mb = sum(b[rng.randrange(lb)] for _ in range(lb)) / lb
        diffs.append(ma - mb)
    diffs.sort()
    point = sum(a) / la - sum(b) / lb
    return {"diff_ms": point, "ci95_low_ms": pct(diffs, 2.5), "ci95_high_ms": pct(diffs, 97.5),
            "resamples": n, "seed": seed}


def winner(metric, a, b, higher_is_better=False):
    """Return (winner, margin text) comparing MySQL value a with DynamoDB value b."""
    if abs(a - b) < 1e-9:
        return "Tie", "0"
    better_a = a > b if higher_is_better else a < b
    w, win, lose = ("mysql", a, b) if better_a else ("dynamodb", b, a)
    if higher_is_better:
        return NAMES[w], f"{abs(win - lose):.2f} pp"
    return NAMES[w], f"{lose - win:.2f} ms ({(lose - win) / lose * 100:.1f}% lower)"


def style(ax):
    for s in ("top", "right"):
        ax.spines[s].set_visible(False)
    for s in ("left", "bottom"):
        ax.spines[s].set_color("#b9b9b4")
    ax.tick_params(colors=MUTED, labelsize=9)
    ax.yaxis.grid(True, color=GRID, lw=0.8)
    ax.set_axisbelow(True)


def main():
    data = json.load(open(os.path.join(ROOT, "combined_results.json")))
    by = {db: [r for r in data if r["database"] == db] for db in DBS}

    res = {"source": "combined_results.json", "percentile_method": "linear interpolation", "overall": {}, "per_operation": {}}
    for db in DBS:
        res["overall"][db] = stats(by[db])
        res["per_operation"][db] = {op: stats([r for r in by[db] if r["operation"] == op]) for op in OPS}

    m, d = res["overall"]["mysql"], res["overall"]["dynamodb"]
    rows = []
    for label, key in (("Avg Response Time (ms)", "avg_ms"), ("P50 Response Time (ms)", "p50_ms"),
                       ("P95 Response Time (ms)", "p95_ms"), ("P99 Response Time (ms)", "p99_ms")):
        w, margin = winner(key, m[key], d[key])
        rows.append((label, f"{m[key]:.2f}", f"{d[key]:.2f}", w, margin))
    w, margin = winner("success", m["success_rate_pct"], d["success_rate_pct"], higher_is_better=True)
    rows.append(("Success Rate (%)", f"{m['success_rate_pct']:.1f}", f"{d['success_rate_pct']:.1f}", w, margin))
    rows.append(("Total Operations", str(m["count"]), str(d["count"]), "", ""))
    res["comparison_table"] = [dict(zip(("metric", "mysql", "dynamodb", "winner", "margin"), r)) for r in rows]

    op_rows = []
    for op in OPS:
        a = res["per_operation"]["mysql"][op]["avg_ms"]
        b = res["per_operation"]["dynamodb"][op]["avg_ms"]
        faster = "MySQL" if a < b else "DynamoDB"
        diff = abs(a - b)
        op_rows.append((OP_LABEL[op], f"{a:.2f}", f"{b:.2f}",
                        f"{faster} by {diff:.2f} ms ({diff / max(a, b) * 100:.1f}%)"))
    res["operation_table"] = [dict(zip(("operation", "mysql_avg_ms", "dynamodb_avg_ms", "faster_by"), r)) for r in op_rows]

    # Detailed per-op percentiles too (for the report text).
    detail = []
    for op in OPS:
        for db in DBS:
            s = res["per_operation"][db][op]
            detail.append((OP_LABEL[op], NAMES[db], f"{s['avg_ms']:.2f}", f"{s['p50_ms']:.2f}", f"{s['p95_ms']:.2f}",
                           f"{s['p99_ms']:.2f}", f"{s['min_ms']:.2f}", f"{s['max_ms']:.2f}", f"{s['success_rate_pct']:.0f}"))

    # Sensitivity check: drop each run's very first request (cold connection
    # from a freshly started runner task) and recompute the overall numbers.
    warm = {}
    for db in DBS:
        recs = sorted(by[db], key=lambda r: r["timestamp"])[1:]
        warm[db] = stats(recs)
    res["overall_excluding_first_request"] = warm

    # Bootstrap CI for the MySQL - DynamoDB mean difference (positive =
    # MySQL slower). If the interval contains 0, 150 samples can't tell the
    # two averages apart.
    ms = lambda db, op=None: [r["response_time"] for r in by[db] if op is None or r["operation"] == op]
    boot = {"overall": bootstrap_mean_diff(ms("mysql"), ms("dynamodb"))}
    for op in OPS:
        boot[op] = bootstrap_mean_diff(ms("mysql", op), ms("dynamodb", op))
    res["bootstrap_mean_diff_mysql_minus_dynamodb"] = boot

    os.makedirs(os.path.join(ROOT, "analysis"), exist_ok=True)
    json.dump(res, open(os.path.join(ROOT, "analysis", "analysis_results.json"), "w"), indent=2)

    md = ["Data source: `combined_results.json` (300 records: 150 MySQL + 150 DynamoDB)", "",
          "| Metric | MySQL | DynamoDB | Winner | Margin |", "|---|---|---|---|---|"]
    md += [f"| {' | '.join(r)} |" for r in rows]
    md += ["", "| Operation | MySQL Avg (ms) | DynamoDB Avg (ms) | Faster By |", "|---|---|---|---|"]
    md += [f"| {' | '.join(r)} |" for r in op_rows]
    md += ["", "| Operation | Database | Avg | P50 | P95 | P99 | Min | Max | Success % |", "|---|---|---|---|---|---|---|---|---|"]
    md += [f"| {' | '.join(r)} |" for r in detail]
    md += ["", "Sensitivity: overall stats without each run's first request (149 ops each)", "",
           "| Database | Avg | P50 | P95 | P99 | Max |", "|---|---|---|---|---|---|"]
    md += [f"| {NAMES[db]} | {warm[db]['avg_ms']:.2f} | {warm[db]['p50_ms']:.2f} | {warm[db]['p95_ms']:.2f} | "
           f"{warm[db]['p99_ms']:.2f} | {warm[db]['max_ms']:.2f} |" for db in DBS]
    md += ["", f"Bootstrap 95% CI for mean difference, MySQL minus DynamoDB ({BOOT_N:,} resamples, seed {BOOT_SEED}; "
           "positive = MySQL slower)", "",
           "| Scope | Mean difference (ms) | 95% CI (ms) | CI contains 0? |", "|---|---|---|---|"]
    for k in ("overall", *OPS):
        b = boot[k]
        lab = "All 150 ops" if k == "overall" else OP_LABEL[k]
        zero = "yes" if b["ci95_low_ms"] <= 0 <= b["ci95_high_ms"] else "no"
        md.append(f"| {lab} | {b['diff_ms']:+.2f} | [{b['ci95_low_ms']:+.2f}, {b['ci95_high_ms']:+.2f}] | {zero} |")
    open(os.path.join(ROOT, "analysis", "tables.md"), "w").write("\n".join(md) + "\n")
    print("\n".join(md))

    out = os.path.join(ROOT, "screenshots", "analysis")
    os.makedirs(out, exist_ok=True)
    plt.rcParams.update({"font.size": 10, "text.color": INK, "axes.labelcolor": MUTED})

    # 1) Box plot: overall + per operation, both databases side by side.
    fig, ax = plt.subplots(figsize=(10, 4.8))
    groups = ["overall", *OPS]
    for gi, g in enumerate(groups):
        for di, db in enumerate(DBS):
            xs = [r["response_time"] for r in by[db] if g == "overall" or r["operation"] == g]
            pos = gi * 3 + di
            bp = ax.boxplot([xs], positions=[pos], widths=0.75, patch_artist=True, showfliers=True,
                            medianprops={"color": "white", "lw": 2},
                            flierprops={"marker": "o", "markersize": 4, "markerfacecolor": COLOR[db],
                                        "markeredgecolor": "white", "alpha": 0.9})
            for patch in bp["boxes"]:
                patch.set(facecolor=COLOR[db], edgecolor=COLOR[db])
            for k in ("whiskers", "caps"):
                for line in bp[k]:
                    line.set(color=COLOR[db], lw=1.4)
    ax.set_xticks([gi * 3 + 0.5 for gi in range(len(groups))])
    ax.set_xticklabels(["All 150 ops", "create_cart", "add_items", "get_cart"])
    ax.set_ylabel("response time (ms)")
    ax.set_yscale("log")
    ax.yaxis.set_major_formatter(matplotlib.ticker.FuncFormatter(lambda v, _: f"{v:g}"))
    ax.set_title("Response time distribution by database (log scale; box = P25-P75, line = median)",
                 loc="left", fontsize=11)
    ax.legend(handles=[matplotlib.patches.Patch(color=COLOR[db], label=NAMES[db]) for db in DBS],
              frameon=False, loc="upper right")
    style(ax)
    fig.tight_layout()
    fig.savefig(os.path.join(out, "latency_boxplot.png"), dpi=150)
    plt.close(fig)

    # 2) Per-operation bars: average with P95 as a thin tick above.
    fig, ax = plt.subplots(figsize=(9, 4.6))
    w = 0.36
    for di, db in enumerate(DBS):
        xs = [i + (di - 0.5) * (w + 0.02) for i in range(len(OPS))]
        avgs = [res["per_operation"][db][op]["avg_ms"] for op in OPS]
        p95s = [res["per_operation"][db][op]["p95_ms"] for op in OPS]
        ax.bar(xs, avgs, width=w, color=COLOR[db], label=f"{NAMES[db]} average", zorder=2)
        ax.scatter(xs, p95s, marker="_", s=380, color=COLOR[db], linewidths=2, zorder=3)
        for x, a, p in zip(xs, avgs, p95s):
            ax.text(x, a / 2, f"{a:.2f}", ha="center", va="center", fontsize=9, color="white", fontweight="bold")
            ax.text(x, p + 0.25, f"P95 {p:.1f}", ha="center", va="bottom", fontsize=8, color=MUTED)
    ax.set_xticks(range(len(OPS)))
    ax.set_xticklabels([OP_LABEL[o] for o in OPS])
    ax.set_ylabel("response time (ms)")
    ax.set_title("Average response time per operation (bar) with P95 (tick)", loc="left", fontsize=11)
    ax.legend(frameon=False, loc="upper right")
    style(ax)
    fig.tight_layout()
    fig.savefig(os.path.join(out, "per_operation_avg.png"), dpi=150)
    plt.close(fig)

    # 3) Latency over time: ms since each run's first request.
    fig, axes = plt.subplots(2, 1, figsize=(10, 5.6), sharex=True, sharey=True)
    markers = {"create_cart": "o", "add_items": "s", "get_cart": "^"}
    for ax, db in zip(axes, DBS):
        recs = sorted(by[db], key=lambda r: r["timestamp"])
        t0 = datetime.fromisoformat(recs[0]["timestamp"].replace("Z", "+00:00"))
        ts = [(datetime.fromisoformat(r["timestamp"].replace("Z", "+00:00")) - t0).total_seconds() * 1000 for r in recs]
        ax.plot(ts, [r["response_time"] for r in recs], color=COLOR[db], lw=1, alpha=0.5, zorder=1)
        for op in OPS:
            pts = [(t, r["response_time"]) for t, r in zip(ts, recs) if r["operation"] == op]
            ax.scatter(*zip(*pts), marker=markers[op], s=22, color=COLOR[db], edgecolors="white", linewidths=0.8,
                       label=op, zorder=2)
        ax.set_yscale("log")
        ax.yaxis.set_major_formatter(matplotlib.ticker.FuncFormatter(lambda v, _: f"{v:g}"))
        ax.set_title(f"{NAMES[db]}: whole test took {ts[-1] / 1000:.2f} s", loc="left", fontsize=10)
        ax.set_ylabel("ms (log)")
        ax.legend(frameon=False, loc="upper right", ncol=3, fontsize=8)
        style(ax)
    axes[-1].set_xlabel("milliseconds since the run's first request (each request's start time)")
    fig.suptitle("Response time over the course of each 150-operation run", x=0.01, ha="left", fontsize=11)
    fig.tight_layout()
    fig.savefig(os.path.join(out, "latency_over_time.png"), dpi=150)
    plt.close(fig)
    print("charts written to", out)


if __name__ == "__main__":
    main()
