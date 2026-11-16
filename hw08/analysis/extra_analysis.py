#!/usr/bin/env python3
"""Analysis for the extra experiments (second AWS session).

Reads results/aws_extra/*.json and metrics/extra/**, writes
analysis/extra_results.json + analysis/extra_tables.md, and draws
screenshots/extra/*.png.

    .venv/bin/python analysis/extra_analysis.py
    .venv/bin/python analysis/extra_analysis.py results/local/extra /tmp/out   # dry run on local data

Percentiles inside the result files were computed by the test scripts with
linear interpolation (same method as analysis/analyze.py).
"""
import glob
import json
import os
import sys
from collections import OrderedDict
from datetime import datetime

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SRC = os.path.join(ROOT, sys.argv[1]) if len(sys.argv) > 1 else os.path.join(ROOT, "results", "aws_extra")
OUT = sys.argv[2] if len(sys.argv) > 2 else None
FIG = os.path.join(OUT, "fig") if OUT else os.path.join(ROOT, "screenshots", "extra")
RES_JSON = os.path.join(OUT, "extra_results.json") if OUT else os.path.join(ROOT, "analysis", "extra_results.json")
RES_MD = os.path.join(OUT, "extra_tables.md") if OUT else os.path.join(ROOT, "analysis", "extra_tables.md")

NAMES = {"mysql": "MySQL (RDS)", "dynamodb": "DynamoDB"}
COLOR = {"mysql": "#2a78d6", "dynamodb": "#eb6834"}  # same slots as analyze.py
MODE_COLOR = {"random": "#eb6834", "counter": "#7d4fc4"}
INK, MUTED, GRID = "#1f1f1f", "#6b6b6b", "#e4e4e0"
OPS = ("create", "add", "get_1", "get_50")
OP_LABEL = {"create": "create cart", "add": "add item", "get_1": "GET, 1-item cart", "get_50": "GET, 50-item cart"}


def load(name):
    p = os.path.join(SRC, name)
    return json.load(open(p)) if os.path.exists(p) else None


def style(ax):
    for s in ("top", "right"):
        ax.spines[s].set_visible(False)
    for s in ("left", "bottom"):
        ax.spines[s].set_color("#b9b9b4")
    ax.tick_params(colors=MUTED, labelsize=8.5)
    ax.yaxis.grid(True, color=GRID, lw=0.8)
    ax.set_axisbelow(True)


def ts(s):
    return datetime.fromisoformat(s.replace("Z", "+00:00"))


# ---------------------------------------------------------------- ramp + pool

def phase_pool(samples):
    """Per phase: pool and CPU numbers from consecutive /debug/pool samples."""
    samples = [s for s in samples if "error" not in s]
    phases = OrderedDict()
    for i, s in enumerate(samples):
        phases.setdefault(s["phase"], []).append(i)
    out = OrderedDict()
    for name, idx in phases.items():
        if name == "idle" or len(idx) < 2:
            continue
        ss = [samples[i] for i in idx]
        # Bracket the level with the idle samples just before and after it,
        # so counter deltas cover the whole level (nothing else runs then).
        a = samples[max(idx[0] - 1, 0)]
        b = samples[min(idx[-1] + 1, len(samples) - 1)]
        secs = (ts(b["ts"]) - ts(a["ts"])).total_seconds()
        d = {"samples": len(ss), "seconds": round(secs, 2),
             "api_cpu_util": round((b["cpu_seconds"] - a["cpu_seconds"]) / secs, 3) if secs > 0 else None,
             "goroutines_max": max(x["goroutines"] for x in ss)}
        if "in_use" in a:
            wc = b["wait_count"] - a["wait_count"]
            wd = b["wait_duration_ms"] - a["wait_duration_ms"]
            d.update({"max_open": b["max_open"], "open_max": max(x["open"] for x in ss),
                      "in_use_max": max(x["in_use"] for x in ss),
                      "in_use_mean": round(sum(x["in_use"] for x in ss) / len(ss), 2),
                      "samples_at_cap": sum(1 for x in ss if x["in_use"] >= x["max_open"]),
                      "max_idle_closed": b["max_idle_closed"] - a["max_idle_closed"],
                      "wait_count": wc, "wait_ms_total": round(wd, 1),
                      "wait_ms_per_waiter": round(wd / wc, 3) if wc else 0.0})
        if "sdk_retries" in a:
            d["sdk_retries"] = b["sdk_retries"] - a["sdk_retries"]
            d["sdk_throttle_retries"] = b["sdk_throttle_retries"] - a["sdk_throttle_retries"]
        out[name] = d
    return out


def ramp_summary(r):
    pool = phase_pool(r["pool_samples"])
    levels = []
    for lv in r["levels"] + r.get("pool_variants", []):
        p = pool.get(lv["phase"], {})
        # pool waits per DB call: every call except none uses a connection
        if "wait_count" in p:
            p = dict(p, waits_per_call=round(p["wait_count"] / lv["total_ops"], 3))
        # The ramp counts a GET as failed when it returns 200 but with the
        # wrong number of items. With every status 2xx, those are stale reads.
        non2xx = sum(n for st, n in lv["status_counts"].items() if not st.startswith("2"))
        stale = sum(lv["per_op"][op]["errors"] for op in ("get_1", "get_50")) if non2xx == 0 else None
        levels.append({"phase": lv["phase"], "concurrency": lv["concurrency"],
                       "http_errors": non2xx, "stale_gets": stale,
                       "gets": lv["per_op"]["get_1"]["count"] + lv["per_op"]["get_50"]["count"],
                       "pool_max_open": lv.get("pool_max_open", p.get("max_open")),
                       "throughput_ops_s": lv["throughput_ops_s"], "sessions_per_s": lv["sessions_per_s"],
                       "total_ops": lv["total_ops"], "errors": lv["errors"], "status_counts": lv["status_counts"],
                       "wall_s": lv["wall_s"], "runner_cpu_util": lv["runner_cpu_util"],
                       "per_op": lv["per_op"], "pool": p})
    return {"backend": r["backend"], "levels": levels, "mysql_status": r.get("mysql_status", {})}


def chart_ramp(ramps):
    fig, axes = plt.subplots(1, 4, figsize=(11.5, 3.2), sharey=False)
    for ax, op in zip(axes, OPS):
        for db, r in ramps.items():
            lv = [l for l in r["levels"] if not l["phase"].startswith("c100_pool")]
            xs = [l["concurrency"] for l in lv]
            ax.plot(xs, [l["per_op"][op]["p50"] for l in lv], "-o", color=COLOR[db], lw=2, ms=4,
                    label=f"{NAMES[db]} P50")
            ax.plot(xs, [l["per_op"][op]["p99"] for l in lv], "--", color=COLOR[db], lw=1.4,
                    label=f"{NAMES[db]} P99")
        ax.set_title(OP_LABEL[op], fontsize=10, color=INK)
        ax.set_xticks([10, 25, 50, 100])
        ax.set_xlabel("concurrent sessions", fontsize=8.5, color=MUTED)
        style(ax)
    axes[0].set_ylabel("response time (ms)", fontsize=9, color=MUTED)
    h, l = axes[0].get_legend_handles_labels()
    fig.legend(h, l, loc="upper center", ncol=4, frameon=False, fontsize=8.5, bbox_to_anchor=(0.5, 1.04))
    fig.tight_layout(rect=(0, 0, 1, 0.92))
    fig.savefig(os.path.join(FIG, "ramp_latency.png"), dpi=170, bbox_inches="tight")
    plt.close(fig)

    fig, ax = plt.subplots(figsize=(5.6, 3.1))
    for db, r in ramps.items():
        lv = [l for l in r["levels"] if not l["phase"].startswith("c100_pool")]
        xs = [l["concurrency"] for l in lv]
        ys = [l["throughput_ops_s"] for l in lv]
        ax.plot(xs, ys, "-o", color=COLOR[db], lw=2, ms=4, label=NAMES[db])
        ax.annotate(f"{ys[-1]:.0f}", (xs[-1], ys[-1]), xytext=(5, 0), textcoords="offset points",
                    fontsize=8, color=INK, va="center")
    ax.set_xticks([10, 25, 50, 100])
    ax.set_xlabel("concurrent sessions", fontsize=9, color=MUTED)
    ax.set_ylabel("API calls per second", fontsize=9, color=MUTED)
    ax.set_ylim(bottom=0)
    ax.legend(frameon=False, fontsize=8.5)
    style(ax)
    fig.tight_layout()
    fig.savefig(os.path.join(FIG, "ramp_throughput.png"), dpi=170, bbox_inches="tight")
    plt.close(fig)


def chart_pool(raw):
    ss = [s for s in raw["pool_samples"] if "error" not in s]
    t0 = ts(ss[0]["ts"])
    t = [(ts(s["ts"]) - t0).total_seconds() for s in ss]
    fig, axes = plt.subplots(3, 1, figsize=(10, 6.2), sharex=True)
    axes[0].step(t, [s["in_use"] for s in ss], where="post", color=COLOR["mysql"], lw=1.6, label="in use")
    axes[0].step(t, [s["max_open"] for s in ss], where="post", color=MUTED, lw=1, ls="--", label="MaxOpenConns")
    axes[0].set_ylabel("connections", fontsize=8.5, color=MUTED)
    axes[0].legend(frameon=False, fontsize=8, loc="upper left", bbox_to_anchor=(1.0, 1.0))
    # waits per second and API CPU between consecutive samples
    wt, wr, cpu = [], [], []
    for a, b in zip(ss, ss[1:]):
        dt = (ts(b["ts"]) - ts(a["ts"])).total_seconds()
        if dt <= 0:
            continue
        wt.append((ts(b["ts"]) - t0).total_seconds())
        wr.append((b["wait_count"] - a["wait_count"]) / dt)
        cpu.append(100 * (b["cpu_seconds"] - a["cpu_seconds"]) / dt)
    axes[1].plot(wt, wr, color=COLOR["mysql"], lw=1.3)
    axes[1].set_ylabel("pool waits / s", fontsize=8.5, color=MUTED)
    axes[2].plot(wt, cpu, color="#3b8a4f", lw=1.3)
    axes[2].axhline(25, color=MUTED, ls="--", lw=1)
    axes[2].text(0.005, 0.97, "dashed line: the task's 0.25 vCPU quota (25% of one core)", fontsize=7.5,
                 color=MUTED, va="top", ha="left", transform=axes[2].transAxes)
    axes[2].set_ylim(0, max(cpu) * 1.35)
    axes[2].set_ylabel("API CPU (% of 1 core)", fontsize=8.5, color=MUTED)
    axes[2].set_xlabel("seconds since ramp start", fontsize=8.5, color=MUTED)
    # phase labels
    spans = OrderedDict()
    for s, tt in zip(ss, t):
        if s["phase"] != "idle":
            spans.setdefault(s["phase"], [tt, tt])[1] = tt
    for ax in axes:
        style(ax)
        for name, (a, b) in spans.items():
            ax.axvspan(a, b, color="#f0f0ec", zorder=0)
    for name, (a, b) in spans.items():
        lab = name.replace("_pool", "\npool ").replace("c", "c=", 1) if name != "warmup" else "warm"
        axes[0].text((a + b) / 2, 1.02, lab, ha="center", va="bottom", fontsize=7.5, color=INK,
                     transform=axes[0].get_xaxis_transform())
    fig.tight_layout()
    fig.savefig(os.path.join(FIG, "pool_stats.png"), dpi=170, bbox_inches="tight")
    plt.close(fig)


# ---------------------------------------------------------------- bursts

def chart_bursts(bursts):
    fig, (ax, ax2) = plt.subplots(1, 2, figsize=(10.5, 3.3), gridspec_kw={"width_ratios": [1.25, 1]})
    names = list(bursts)
    metrics = ("p50", "p95", "p99")
    w = 0.8 / len(names)
    for i, n in enumerate(names):
        mode = n.split("-")[0]
        vals = [bursts[n]["latency_ms"][m] for m in metrics]
        xs = [j + (i - (len(names) - 1) / 2) * w for j in range(len(metrics))]
        bars = ax.bar(xs, vals, w * 0.92, color=MODE_COLOR[mode], alpha=1.0 if n.endswith("1") else 0.6,
                      label=f"{mode} ids, run {n.split('-')[-1]}")
        for x, v in zip(xs, vals):
            ax.text(x, v, f"{v:.0f}", ha="center", va="bottom", fontsize=7, color=INK)
    ax.set_xticks(range(len(metrics)))
    ax.set_xticklabels([m.upper() for m in metrics])
    ax.set_ylabel("create_cart response time (ms)", fontsize=8.5, color=MUTED)
    ax.legend(frameon=False, fontsize=7.5, ncol=2)
    style(ax)
    for n in names:
        mode = n.split("-")[0]
        q = bursts[n]["quantiles"]
        ax2.plot(q, range(len(q)), color=MODE_COLOR[mode], lw=1.6 if n.endswith("1") else 1.0,
                 alpha=1.0 if n.endswith("1") else 0.6, label=n)
    ax2.set_xscale("log")
    ax2.set_xlabel("create_cart response time (ms, log)", fontsize=8.5, color=MUTED)
    ax2.set_ylabel("percentile", fontsize=8.5, color=MUTED)
    ax2.legend(frameon=False, fontsize=7.5)
    style(ax2)
    fig.tight_layout()
    fig.savefig(os.path.join(FIG, "partition_key.png"), dpi=170, bbox_inches="tight")
    plt.close(fig)


# ---------------------------------------------------------------- cloudwatch

def cw_summary(sub):
    out = {}
    for p in sorted(glob.glob(os.path.join(ROOT, "metrics", "extra", sub, "*.json"))):
        d = json.load(open(p))
        for r in d["MetricDataResults"]:
            vals = r["Values"]
            out[r["Id"]] = {"points": len(vals), "max": round(max(vals), 3) if vals else None,
                            "sum": round(sum(vals), 3) if vals else 0}
    return out


# ---------------------------------------------------------------- main

def main():
    os.makedirs(FIG, exist_ok=True)
    res = {"source_dir": os.path.relpath(SRC, ROOT)}
    md = ["# Extra experiments: tables", "", f"Source: `{os.path.relpath(SRC, ROOT)}/`.", ""]

    ramps_raw = {db: load(f"ramp_{db}.json") for db in ("mysql", "dynamodb")}
    ramps = {db: ramp_summary(r) for db, r in ramps_raw.items() if r}
    res["ramp"] = ramps
    if ramps:
        md += ["## Concurrency ramp (200 sessions x 53 calls per level)", "",
               "| DB | Sessions | Calls/s | HTTP errors | Stale GETs | create P50/P99 | add P50/P99 | GET 1-item P50/P99 | GET 50-item P50/P99 | API CPU |",
               "|---|---|---|---|---|---|---|---|---|---|"]
        for db, r in ramps.items():
            for l in r["levels"]:
                po = l["per_op"]
                cell = lambda op: f"{po[op]['p50']:.2f} / {po[op]['p99']:.2f}"
                tag = f"{l['concurrency']}" + (f" (pool {l['pool_max_open']})" if "pool" in l["phase"] else "")
                cpu = l["pool"].get("api_cpu_util")
                md.append(f"| {NAMES[db]} | {tag} | {l['throughput_ops_s']:.0f} | {l['http_errors']} | {l['stale_gets']}/{l['gets']} | {cell('create')} | "
                          f"{cell('add')} | {cell('get_1')} | {cell('get_50')} | "
                          f"{'' if cpu is None else f'{cpu * 100:.0f}%'} |")
        md.append("")
        if "mysql" in ramps:
            md += ["## MySQL pool during the ramp (from /debug/pool, 200 ms samples)", "",
                   "| Phase | MaxOpen | in-use max | in-use mean | samples at cap | waits | waits per call | avg wait per waiter (ms) | closed by MaxIdle |",
                   "|---|---|---|---|---|---|---|---|---|"]
            for l in ramps["mysql"]["levels"]:
                p = l["pool"]
                if not p:
                    continue
                md.append(f"| {l['phase']} | {p['max_open']} | {p['in_use_max']} | {p['in_use_mean']} | "
                          f"{p['samples_at_cap']}/{p['samples']} | {p['wait_count']} | {p.get('waits_per_call')} | "
                          f"{p['wait_ms_per_waiter']} | {p['max_idle_closed']} |")
            md += ["", "MySQL server status: " + json.dumps(ramps["mysql"]["mysql_status"]), ""]
        chart_ramp(ramps)
        if ramps_raw.get("mysql"):
            chart_pool(ramps_raw["mysql"])

    bursts = OrderedDict()
    for mode in ("random", "counter"):
        for i in (1, 2):
            b = load(f"burst_{mode}_{i}.json") or (load(f"burst_{mode}.json") if i == 1 else None)
            if b:
                bursts[f"{mode}-{i}"] = b
    if bursts:
        res["bursts"] = {n: {k: b[k] for k in ("creates", "concurrency", "wall_s", "throughput_creates_s", "success",
                                                "errors", "status_counts", "latency_ms", "sdk_retries",
                                                "sdk_throttle_retries", "api_cpu_util", "ids")} for n, b in bursts.items()}
        md += ["## Partition key experiment (creates only, 100 concurrent)", "",
               "| Run | Creates/s | Errors | Mean | P50 | P95 | P99 | Max | SDK retries | throttle retries | API CPU | ids contiguous |",
               "|---|---|---|---|---|---|---|---|---|---|---|---|"]
        for n, b in bursts.items():
            L = b["latency_ms"]
            md.append(f"| {n} | {b['throughput_creates_s']:.0f} | {b['errors']} | {L['mean']:.2f} | {L['p50']:.2f} | "
                      f"{L['p95']:.2f} | {L['p99']:.2f} | {L['max']:.2f} | {b['sdk_retries']} | "
                      f"{b['sdk_throttle_retries']} | {b['api_cpu_util'] * 100:.0f}% | {b['ids']['contiguous']} |")
        md.append("")
        chart_bursts(bursts)

    probe = load("probe_dynamodb.json") or load("probe.json")
    if probe:
        res["probe"] = [{k: r[k] for k in ("iterations", "stale", "stale_rate", "never_converged", "max_convergence_us",
                                           "errors", "write_latency_us", "first_read_latency_us",
                                           "write_ack_to_read_start_us", "elapsed_ms")}
                        | {"kind": r["request"]["kind"], "consistent": r["request"]["consistent"],
                           "stale_events": r["stale_events"]} for r in probe["runs"]]
        md += ["## Server-side consistency probe (DynamoDB)", "",
               "| Kind | Read mode | Iterations | Stale | Stale rate | Max convergence (ms) | Write P50 (ms) | Read P50 (ms) | Ack->read gap P50 (us) |",
               "|---|---|---|---|---|---|---|---|---|"]
        for r in res["probe"]:
            md.append(f"| {r['kind']} | {'strong' if r['consistent'] else 'eventual'} | {r['iterations']} | {r['stale']} | "
                      f"{r['stale_rate'] * 100:.3f}% | {r['max_convergence_us'] / 1000:.2f} | "
                      f"{r['write_latency_us']['p50'] / 1000:.2f} | {r['first_read_latency_us']['p50'] / 1000:.2f} | "
                      f"{r['write_ack_to_read_start_us']['p50']:.1f} |")
        md.append("")

    hist = {db: load(f"history_{db}.json") for db in ("mysql", "dynamodb")}
    hist = {k: v for k, v in hist.items() if v}
    if hist:
        res["history"] = hist
        md += ["## Customer history (GET /customers/{id}/shopping-carts)", "",
               "| DB | Call | Mean | P50 | P95 | P99 | Returned |", "|---|---|---|---|---|---|---|"]
        for db, h in hist.items():
            for k, s in h["latency_ms"].items():
                md.append(f"| {NAMES[db]} | {k} | {s['mean']:.2f} | {s['p50']:.2f} | {s['p95']:.2f} | {s['p99']:.2f} | "
                          f"{h['returned'].get(k, '')} |")
        md += ["", "| DB | Read-after-create attempts | Missing on first list | Rate |", "|---|---|---|---|"]
        for db, h in hist.items():
            r = h["read_after_create"]
            md.append(f"| {NAMES[db]} | {r['attempts']} | {r['missing_on_first_list']} | {r['missing_rate'] * 100:.1f}% |")
        md.append("")

    cw = {sub: cw_summary(sub) for sub in ("mysql", "dynamodb")}
    res["cloudwatch"] = cw
    if any(cw.values()):
        md += ["## CloudWatch (1-minute datapoints over the experiment windows)", ""]
        for sub, d in cw.items():
            md.append(f"**{sub}**: " + ", ".join(f"{k} max {v['max']} (sum {v['sum']}, {v['points']} pts)"
                                                  for k, v in d.items()))
            md.append("")

    json.dump(res, open(RES_JSON, "w"), indent=2)
    open(RES_MD, "w").write("\n".join(md) + "\n")
    print(f"wrote {RES_JSON}, {RES_MD}, charts in {FIG}")


if __name__ == "__main__":
    main()
