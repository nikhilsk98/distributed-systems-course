#!/usr/bin/env python3
"""Turn metrics/<db>/*.json into PNG charts in screenshots/<db>/.

Test runs from results/aws_timeline.json are shaded so it's clear which
datapoints line up with which test.

    .venv/bin/python scripts/plot_metrics.py mysql
    .venv/bin/python scripts/plot_metrics.py dynamodb
    .venv/bin/python scripts/plot_metrics.py metrics/extra/mysql screenshots/extra/cloudwatch_mysql
"""
import glob
import json
import os
import sys
from datetime import datetime

import matplotlib

matplotlib.use("Agg")
import matplotlib.dates as mdates  # noqa: E402
import matplotlib.pyplot as plt  # noqa: E402

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
PALETTE = ["#2a78d6", "#eb6834", "#1baf7a", "#eda100", "#e87ba4", "#008300"]  # validated categorical order

TITLES = {
    "ecs_cpu_memory": ("ECS service CPU / memory (%)", "%"),
    "rds_cpu": ("RDS CPUUtilization (%)", "%"),
    "rds_connections": ("RDS DatabaseConnections", "connections"),
    "rds_iops": ("RDS Read/Write IOPS", "IOPS"),
    "rds_latency": ("RDS Read/Write latency (ms)", "ms"),
    "rds_memory": ("RDS FreeableMemory (MB)", "MB"),
    "ddb_latency": ("DynamoDB SuccessfulRequestLatency (ms)", "ms"),
    "ddb_request_count": ("DynamoDB requests per minute (by operation)", "requests"),
    "ddb_consumed_capacity": ("DynamoDB consumed capacity units (per minute)", "units"),
    "ddb_throttles": ("DynamoDB throttled requests / throttle events", "count"),
    "ddb_errors": ("DynamoDB UserErrors / SystemErrors / ConditionalCheckFailed", "count"),
}


def parse(ts):
    return datetime.fromisoformat(str(ts).replace("Z", "+00:00"))


def main():
    db = sys.argv[1]
    if "/" in db:  # explicit metrics dir + output dir (extra experiments)
        src, outdir = os.path.join(ROOT, db), os.path.join(ROOT, sys.argv[2])
    else:
        src, outdir = os.path.join(ROOT, "metrics", db), os.path.join(ROOT, "screenshots", db)
    os.makedirs(outdir, exist_ok=True)
    timeline = json.load(open(os.path.join(ROOT, "results", "aws_timeline.json")))

    for path in sorted(glob.glob(os.path.join(src, "*.json"))):
        name = os.path.splitext(os.path.basename(path))[0]
        data = json.load(open(path))
        title, unit = TITLES.get(name, (name, ""))
        fig, ax = plt.subplots(figsize=(10, 4.2))
        plotted = False
        for i, r in enumerate(data["MetricDataResults"]):
            if not r["Timestamps"]:
                continue
            pts = sorted(zip(map(parse, r["Timestamps"]), r["Values"]))
            xs, ys = zip(*pts)
            if name == "rds_latency":
                ys = [y * 1000 for y in ys]  # seconds -> ms
            if name == "rds_memory":
                ys = [y / 1e6 for y in ys]
            ax.plot(xs, ys, marker="o", ms=3, lw=1.6, color=PALETTE[i % len(PALETTE)], label=r["Id"])
            plotted = True
        w0, w1 = parse(data["_window"]["start"]), parse(data["_window"]["end"])
        for run in timeline:
            s, e = parse(run["task_started_at"] or run["requested_at"]), parse(run["task_stopped_at"] or run["finished_at"])
            if e < w0 or s > w1:
                continue
            ax.axvspan(s, e, color="#999999", alpha=0.15)
            ax.text(s, 1.0, run["label"] if run["label"] == run["kind"] else f"{run['label']} {run['kind']}", transform=ax.get_xaxis_transform(),
                    fontsize=7, va="top", rotation=90, color="#555555")
        ax.set_xlim(w0, w1)
        ax.set_title(title, fontsize=11, loc="left")
        ax.set_ylabel(unit)
        ax.set_xlabel("time (UTC), 1-minute datapoints; shaded = test runner task running")
        ax.xaxis.set_major_formatter(mdates.DateFormatter("%H:%M"))
        ax.grid(alpha=0.3)
        for side in ("top", "right"):
            ax.spines[side].set_visible(False)
        if plotted:
            ax.legend(fontsize=8, loc="upper right", frameon=False)
        else:
            ax.text(0.5, 0.5, "no datapoints reported in this window (metric stayed at zero / not emitted)",
                    transform=ax.transAxes, ha="center", va="center", color="#555555")
        fig.tight_layout()
        out = os.path.join(outdir, f"{name}.png")
        fig.savefig(out, dpi=130)
        plt.close(fig)
        print(out)


if __name__ == "__main__":
    main()
