"""Turn load-test CSV logs into staleness numbers, tables and figures.

Usage: python analysis/plot.py RESULTS_DIR FIGURE_DIR

Staleness definitions (computed per key from the op log, so they are exact
under concurrency):
  strict_stale  a read returned version v although a write to the same key
                with version > v had already been acked before the read began
                (read-your-acked-writes violation; should be 0 when W+R > N).
  window_stale  not strict, but a write to the key with version > v had
                started and not yet been acked when the read began, i.e. the
                read landed inside that write's inconsistency window.
"""
import glob
import json
import os
import re
import sys

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt
import numpy as np
import pandas as pd

RATIOS = ["01", "10", "50", "90"]
CONFIGS = ["lf_w5r1", "lf_w1r5", "lf_w3r3", "ll_w5r1"]
NAMES = {"lf_w5r1": "LF W=5 R=1", "lf_w1r5": "LF W=1 R=5", "lf_w3r3": "LF W=3 R=3", "ll_w5r1": "Leaderless W=5 R=1"}
SHORT = {"lf_w5r1": "LF 5/1", "lf_w1r5": "LF 1/5", "lf_w3r3": "LF 3/3", "ll_w5r1": "LL 5/1"}
COLORS = {"lf_w5r1": "#257de0", "lf_w1r5": "#f47230", "lf_w3r3": "#00b894", "ll_w5r1": "#f2a600"}


def vnum(s):
    """'counter:nX' -> sortable int (counter*10 + X); missing -> 0."""
    if not isinstance(s, str) or ":" not in s:
        return 0
    c, n = s.split(":", 1)
    return int(c) * 10 + (int(n[1:]) if n[1:].isdigit() else 0)


def load(path):
    df = pd.read_csv(path, dtype={"key": str, "version": str})
    df["v"] = df["version"].map(vnum)
    return df


def staleness(df):
    """Annotate reads with strict/window staleness and the read-write gaps."""
    w = df[(df.op == "write") & (df.status == 201)]
    r = df[(df.op == "read") & df.status.isin([200, 404])].copy()
    allw = df[df.op == "write"]
    n = len(r)
    strict = np.zeros(n, bool)
    window = np.zeros(n, bool)
    gap_prev = np.full(n, np.nan)  # read start - start of latest earlier write
    coord_node = np.full(n, -1)  # node that coordinated that write
    wgroups = {k: g for k, g in w.groupby("key")}
    agroups = {k: g for k, g in allw.groupby("key")}
    ridx = {k: np.asarray(idx) for k, idx in r.groupby("key").indices.items()}
    rs_all, rv_all = r.start_ns.to_numpy(), r.v.to_numpy()
    for key, idx in ridx.items():
        rs, rv = rs_all[idx], rv_all[idx]
        g = wgroups.get(key)
        if g is not None:
            # strict: max version among writes acked before read start
            ends = g.end_ns.to_numpy()
            order = np.argsort(ends)
            ends_s, vmax = ends[order], np.maximum.accumulate(g.v.to_numpy()[order])
            pos = np.searchsorted(ends_s, rs, side="left") - 1
            acked_max = np.where(pos >= 0, vmax[np.clip(pos, 0, None)], 0)
            strict[idx] = rv < acked_max
            # window: a write in flight at read start with a higher version
            st, en, vv = g.start_ns.to_numpy(), g.end_ns.to_numpy(), g.v.to_numpy()
            so = np.argsort(st)
            st, en, vv = st[so], en[so], vv[so]
            hi = np.searchsorted(st, rs, side="right")
            lo = np.searchsorted(st, rs - 3_000_000_000, side="left")
            for j in range(len(idx)):
                if strict[idx[j]]:
                    continue
                sl = slice(lo[j], hi[j])
                if np.any((en[sl] > rs[j]) & (vv[sl] > rv[j])):
                    window[idx[j]] = True
        a = agroups.get(key)
        if a is not None:
            ast = a.start_ns.to_numpy()
            ao = np.argsort(ast)
            ast, anode = ast[ao], a.node.to_numpy()[ao]
            p = np.searchsorted(ast, rs, side="right") - 1
            ok = p >= 0
            gap_prev[idx[ok]] = (rs[ok] - ast[p[ok]]) / 1e6
            coord_node[idx[ok]] = anode[p[ok]]
    r["strict"], r["window"], r["gap_prev_ms"], r["coord_node"] = strict, window, gap_prev, coord_node
    # write -> next read of the same key
    gaps_next = []
    for key, g in allw.groupby("key"):
        if key not in ridx:
            continue
        rstarts = np.sort(rs_all[ridx[key]])
        p = np.searchsorted(rstarts, g.start_ns.to_numpy(), side="left")
        ok = p < len(rstarts)
        gaps_next.append((rstarts[p[ok]] - g.start_ns.to_numpy()[ok]) / 1e6)
    gap_next = np.concatenate(gaps_next) if gaps_next else np.array([])
    return r, gap_next


def pct(a, q):
    return float(np.percentile(a, q)) if len(a) else float("nan")


def dist_panel(ax_h, ax_c, data, title, unit="ms"):
    """Log-x histogram + CDF with p50/p95/p99 markers for each config."""
    allv = np.concatenate([d for d in data.values() if len(d)]) if data else np.array([1.0])
    lo = max(0.05, np.min(allv[allv > 0]) if np.any(allv > 0) else 0.05)
    bins = np.logspace(np.log10(lo), np.log10(max(allv.max(), lo * 10)), 60)
    for cfg, d in data.items():
        d = np.clip(d, lo, None)
        ax_h.hist(d, bins=bins, histtype="step", lw=1.4, color=COLORS[cfg], label=NAMES[cfg],
                  weights=np.full(len(d), 100.0 / max(len(d), 1)))
        x = np.sort(d)
        y = np.arange(1, len(x) + 1) / len(x)
        ax_c.plot(x, y, lw=1.4, color=COLORS[cfg], label=NAMES[cfg])
        for q, m in ((50, "o"), (95, "s"), (99, "^")):
            ax_c.plot(pct(d, q), q / 100, m, ms=5, color=COLORS[cfg], mec="white", mew=0.8)
    for ax in (ax_h, ax_c):
        ax.set_xscale("log")
        ax.grid(alpha=0.25)
    # Units go in the titles (no x-labels) to keep the 3-row figure short.
    ax_h.set_ylabel("% of ops")
    ax_c.set_ylabel("CDF")
    ax_h.set_title(f"{title} histogram ({unit}, log x)")
    ax_c.set_title(f"{title} CDF ({unit}, log x; ● p50 ■ p95 ▲ p99)")


def gap_panel(ax, data, title):
    """Log-x histogram of time gaps between same-key reads and writes."""
    bins = np.logspace(-1, 5, 61)  # 0.1 ms .. 100 s
    for cfg, d in data.items():
        d = np.clip(d, 0.1, None)
        ax.hist(d, bins=bins, histtype="step", lw=1.4, color=COLORS[cfg], label=NAMES[cfg],
                weights=np.full(len(d), 100.0 / max(len(d), 1)))
        ax.axvline(pct(d, 50), color=COLORS[cfg], ls=":", lw=1.2)
    ax.set_xscale("log")
    ax.set_ylabel("% of pairs")
    ax.set_title(f"{title} (gap ms, log x; dotted = median)")
    ax.grid(alpha=0.25)


def main(results, figdir):
    plt.rcParams.update({"font.size": 8, "axes.titlesize": 8, "axes.labelsize": 7.5,
                         "xtick.labelsize": 7, "ytick.labelsize": 7, "legend.fontsize": 7})
    os.makedirs(figdir, exist_ok=True)
    runs, rows = {}, []
    for path in sorted(glob.glob(os.path.join(results, "*.csv*"))):
        m = re.search(r"(lf|ll)_w(\d)r(\d)_wr(\d+)\.csv", os.path.basename(path))
        if not m:
            continue
        cfg, ratio = f"{m[1]}_w{m[2]}r{m[3]}", m[4]
        df = load(path)
        reads, gap_next = staleness(df)
        writes = df[df.op == "write"]
        # Throughput = ops / nominal measured window (duration_s in the load
        # generator's JSON summary, 45 s), the same definition model.py uses.
        dur = json.load(open(re.sub(r"\.csv(\.gz)?$", ".json", path)))["duration_s"]
        runs[(cfg, ratio)] = (reads, writes, gap_next)
        rl, wl = reads.latency_ms.to_numpy(), writes[writes.status == 201].latency_ms.to_numpy()
        if cfg.startswith("lf"):
            other = reads.node != 0  # follower-served reads
            other_name = "follower"
        else:
            other = (reads.coord_node >= 0) & (reads.node != reads.coord_node)
            other_name = "non-coordinator"
        rows.append(dict(
            config=NAMES[cfg], cfg=cfg, write_pct=int(ratio), ops=len(df), throughput=len(df) / dur,
            reads=len(reads), writes=len(writes),
            read_p50=pct(rl, 50), read_p95=pct(rl, 95), read_p99=pct(rl, 99), read_max=rl.max() if len(rl) else np.nan,
            write_p50=pct(wl, 50), write_p95=pct(wl, 95), write_p99=pct(wl, 99), write_max=wl.max() if len(wl) else np.nan,
            read_errors=int((~df[df.op == "read"].status.isin([200, 404])).sum()),
            write_errors=int((writes.status != 201).sum()),
            strict_stale=int(reads.strict.sum()), window_stale=int(reads.window.sum()),
            window_stale_pct=100 * reads.window.mean() if len(reads) else 0,
            other_kind=other_name, reads_other=int(other.sum()),
            window_stale_other=int((reads.window & other).sum()), strict_stale_other=int((reads.strict & other).sum()),
            window_stale_leader_or_coord=int((reads.window & ~other).sum()),
            gap_prev_p50=float(np.nanpercentile(reads.gap_prev_ms, 50)) if reads.gap_prev_ms.notna().any() else np.nan,
            gap_prev_within_1200ms_pct=100 * float((reads.gap_prev_ms <= 1200).mean()),
        ))
        print(f"{cfg} {ratio}%: {len(df)} ops, strict={rows[-1]['strict_stale']} window={rows[-1]['window_stale']}")
    summary = pd.DataFrame(rows).sort_values(["write_pct", "cfg"])
    summary.to_csv(os.path.join(results, "summary.csv"), index=False)

    # One figure per write ratio: read latency, write latency, read/write gaps.
    for ratio in RATIOS:
        present = [c for c in CONFIGS if (c, ratio) in runs]
        if not present:
            continue
        # Drawn at 9 in wide so text shrinks little when printed at ~7 in.
        fig, axes = plt.subplots(3, 2, figsize=(9, 3.5))
        dist_panel(axes[0, 0], axes[0, 1], {c: runs[(c, ratio)][0].latency_ms.to_numpy() for c in present}, "Read latency")
        dist_panel(axes[1, 0], axes[1, 1],
                   {c: runs[(c, ratio)][1].query("status == 201").latency_ms.to_numpy() for c in present}, "Write latency")
        gap_panel(axes[2, 0], {c: runs[(c, ratio)][0].gap_prev_ms.dropna().to_numpy() for c in present},
                  "Read - preceding write to same key")
        gap_panel(axes[2, 1], {c: runs[(c, ratio)][2] for c in present}, "Write - next read of same key")
        for ax in axes[2]:
            ax.axvspan(0.1, 1200, color="grey", alpha=0.08)
            ax.text(1.0, 0.97, "0-1.2 s replication window", transform=ax.get_xaxis_transform(), ha="left", va="top", fontsize=6.5)
        axes[0, 0].legend(loc="upper center", fontsize=6.5, ncol=2, handlelength=1.2, columnspacing=0.8)
        # No suptitle: the report caption under each figure names the write ratio.
        fig.tight_layout(pad=0.3, h_pad=0.4, w_pad=0.8)
        fig.savefig(os.path.join(figdir, f"dist_wr{ratio}.png"), dpi=220)
        plt.close(fig)

    # Stale reads chart.
    fig, ax = plt.subplots(1, 2, figsize=(9, 2.9))
    x = np.arange(len(RATIOS))
    width = 0.2
    for i, c in enumerate(CONFIGS):
        sub = summary[summary.cfg == c].set_index("write_pct")
        for j, col in enumerate(["window_stale_pct", "strict_stale"]):
            vals = [sub[col].get(int(r), np.nan) for r in RATIOS]
            ax[j].bar(x + (i - 1.5) * width, vals, width - 0.02, color=COLORS[c], label=NAMES[c])
    ax[0].set_ylabel("% of reads that were window-stale")
    ax[1].set_ylabel("strict-stale reads (count)")
    ax[0].set_title("Reads inside an inconsistency window")
    ax[1].set_title("Read-your-acked-writes violations")
    for a in ax:
        a.set_xticks(x, [f"{int(r)}% writes" for r in RATIOS])
        a.grid(axis="y", alpha=0.25)
    ax[1].set_ylim(0, max(1, summary.strict_stale.max() * 1.2))
    if summary.strict_stale.max() == 0:
        ax[1].text(0.5, 0.5, "0 strict-stale reads in all runs\n(W + R > N holds for every config)",
                   transform=ax[1].transAxes, ha="center", va="center", fontsize=8.5)
    ax[0].set_ylim(0, 75)
    ax[0].legend(fontsize=6.5, ncol=2, loc="upper left")
    fig.tight_layout()
    fig.savefig(os.path.join(figdir, "stale_reads.png"), dpi=220)
    plt.close(fig)

    # Markdown tables for the report.
    def md(df, cols, fmt):
        out = ["| " + " | ".join(h for _, h in cols) + " |", "|" + "---|" * len(cols)]
        for _, row in df.iterrows():
            out.append("| " + " | ".join(fmt.get(c, "{}").format(row[c] if c not in ("write_pct", "read_errors", "write_errors") else int(row[c])) for c, _ in cols) + " |")
        return "\n".join(out)

    f1 = {"throughput": "{:.0f}", **{k: "{:.1f}" for k in summary.columns if k != "write_pct" and k.startswith(("read_p", "write_p", "read_max", "write_max"))}}
    perf = md(summary, [("write_pct", "W%"), ("config", "Config"), ("throughput", "ops/s"), ("read_p50", "R p50"),
                        ("read_p95", "R p95"), ("read_p99", "R p99"), ("read_max", "R max"), ("write_p50", "W p50"),
                        ("write_p95", "W p95"), ("write_p99", "W p99"), ("write_max", "W max"),
                        ("read_errors", "R err"), ("write_errors", "W err")], f1)
    summary["short"] = summary.cfg.map(SHORT)
    stale = md(summary, [("write_pct", "W%"), ("short", "Config"), ("reads", "Reads"), ("strict_stale", "Strict"),
                         ("window_stale", "Window"), ("window_stale_pct", "Window %"),
                         ("window_stale_other", "On follower/non-coord"),
                         ("window_stale_leader_or_coord", "On leader/coord"),
                         ("gap_prev_within_1200ms_pct", "Reads ≤1.2 s after write %")],
               {"window_stale_pct": "{:.2f}", "gap_prev_within_1200ms_pct": "{:.1f}"})
    with open(os.path.join(results, "tables.md"), "w") as f:
        f.write("## Throughput and latency (ms)\n\n" + perf + "\n\n## Stale reads\n\n" + stale + "\n")
    print(open(os.path.join(results, "tables.md")).read())


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
