#!/usr/bin/env python3
"""STEP I: in-memory (HW5-style) vs MySQL, from the two raw result files.

Kept separate from analyze.py, which by the assignment's rule reads only
combined_results.json (MySQL vs DynamoDB).

    .venv/bin/python analysis/inmemory_compare.py
"""
import json
import os

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FILES = {"memory": "inmemory_test_results.json", "mysql": "mysql_test_results.json"}
NAMES = {"memory": "In-memory (HW5 style)", "mysql": "MySQL (RDS)"}
COLOR = {"mysql": "#2a78d6", "memory": "#1baf7a"}
OPS = ("create_cart", "add_items", "get_cart")


def pct(xs, p):
    s = sorted(xs)
    k = (len(s) - 1) * p / 100.0
    lo, hi = int(k), min(int(k) + 1, len(s) - 1)
    return s[lo] + (s[hi] - s[lo]) * (k - lo)


def main():
    data = {k: json.load(open(os.path.join(ROOT, f))) for k, f in FILES.items()}
    out = {}
    lines = ["| Operation | In-memory avg (ms) | In-memory P50 | MySQL avg (ms) | MySQL P50 | MySQL - memory (P50) |",
             "|---|---|---|---|---|---|"]
    for op in (*OPS, "all"):
        row = {}
        for k, recs in data.items():
            ms = [r["response_time"] for r in recs if op == "all" or r["operation"] == op]
            row[k] = {"avg_ms": sum(ms) / len(ms), "p50_ms": pct(ms, 50), "p95_ms": pct(ms, 95),
                      "count": len(ms), "success": sum(r["success"] for r in recs if op == "all" or r["operation"] == op)}
        out[op] = row
        lines.append(f"| {op} | {row['memory']['avg_ms']:.2f} | {row['memory']['p50_ms']:.2f} | "
                     f"{row['mysql']['avg_ms']:.2f} | {row['mysql']['p50_ms']:.2f} | "
                     f"+{row['mysql']['p50_ms'] - row['memory']['p50_ms']:.2f} ms |")
    json.dump(out, open(os.path.join(ROOT, "analysis", "inmemory_vs_mysql.json"), "w"), indent=2)
    open(os.path.join(ROOT, "analysis", "inmemory_vs_mysql.md"), "w").write("\n".join(lines) + "\n")
    print("\n".join(lines))

    fig, ax = plt.subplots(figsize=(8.5, 4.2))
    w = 0.36
    for i, k in enumerate(("memory", "mysql")):
        xs = [j + (i - 0.5) * (w + 0.02) for j in range(len(OPS))]
        vals = [out[op][k]["p50_ms"] for op in OPS]
        ax.bar(xs, vals, width=w, color=COLOR[k], label=NAMES[k])
        for x, v in zip(xs, vals):
            ax.text(x, v + 0.12, f"{v:.2f}", ha="center", va="bottom", fontsize=9, color="#1f1f1f")
    ax.set_xticks(range(len(OPS)))
    ax.set_xticklabels([o.upper() for o in OPS])
    ax.set_ylabel("median response time (ms)")
    ax.set_title("Median response time: in-memory vs MySQL (same service, same task, same test)", loc="left", fontsize=11)
    ax.legend(frameon=False)
    for s in ("top", "right"):
        ax.spines[s].set_visible(False)
    ax.yaxis.grid(True, color="#e4e4e0")
    ax.set_axisbelow(True)
    fig.tight_layout()
    fig.savefig(os.path.join(ROOT, "screenshots", "analysis", "inmemory_vs_mysql.png"), dpi=150)


if __name__ == "__main__":
    main()
