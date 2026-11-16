#!/usr/bin/env python3
"""Render official CloudWatch metric images for both AWS sessions.

Uses `aws cloudwatch get-metric-widget-image`, so the PNGs are drawn by
CloudWatch itself (same look as the console), not by my matplotlib code.
The resources are gone, but CloudWatch keeps the 1-minute datapoints for
15 days, so this works after `terraform destroy` too.

Windows come from results/aws_timeline.json: session 1 = the original
runs, session 2 = runs labelled "ext-...". Each test run is shaded.

    scripts/cloudwatch_widgets.py        # -> screenshots/cloudwatch_official/*.png
"""
import base64
import json
import os
import subprocess
from datetime import datetime, timedelta, timezone

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
OUT = os.path.join(ROOT, "screenshots", "cloudwatch_official")
REGION = "us-east-1"
RDS = ["DBInstanceIdentifier", "hw08-mysql"]
ECS = ["ClusterName", "hw08-carts-cluster", "ServiceName", "hw08-carts"]
TABLE = ["TableName", "hw08-shopping-carts"]


def parse(ts):
    """Timeline timestamps mix UTC ("+00:00") and local offsets; normalize to UTC."""
    return datetime.fromisoformat(str(ts).replace("Z", "+00:00")).astimezone(timezone.utc)


def z(dt):
    return dt.strftime("%Y-%m-%dT%H:%M:%SZ")


def window(runs, before=3, after=5):
    s = min(parse(r["requested_at"]) for r in runs) - timedelta(minutes=before)
    e = max(parse(r["finished_at"]) for r in runs) + timedelta(minutes=after)
    return s, e


def bands(runs):
    """One shaded vertical band per test runner task."""
    out = []
    for r in runs:
        s = parse(r["task_started_at"] or r["requested_at"])
        e = parse(r["task_stopped_at"] or r["finished_at"])
        label = r["label"] if r["label"] == r["kind"] else f"{r['label']} {r['kind']}"
        out.append([{"label": label, "value": z(s), "color": "#aaaaaa"}, {"value": z(e)}])
    return out


def render(name, title, metrics, runs, start, end, ylabel, stat="Average"):
    widget = {
        "title": title, "view": "timeSeries", "stacked": False, "region": REGION,
        "metrics": metrics, "stat": stat, "period": 60,
        "start": z(start), "end": z(end),
        "timezone": "+0000", "width": 1000, "height": 420,
        "yAxis": {"left": {"label": ylabel, "min": 0}},
        "annotations": {"vertical": bands(runs)},
    }
    raw = subprocess.check_output(["aws", "cloudwatch", "get-metric-widget-image", "--region", REGION,
                                   "--metric-widget", json.dumps(widget), "--output-format", "png",
                                   "--query", "MetricWidgetImage", "--output", "text"])
    path = os.path.join(OUT, f"{name}.png")
    with open(path, "wb") as f:
        f.write(base64.b64decode(raw))
    with open(os.path.join(OUT, f"{name}.widget.json"), "w") as f:
        json.dump(widget, f, indent=2)
    print(path)


def main():
    os.makedirs(OUT, exist_ok=True)
    tl = json.load(open(os.path.join(ROOT, "results", "aws_timeline.json")))
    sessions = {
        "s1": [r for r in tl if not r["label"].startswith("ext")],
        "s2": [r for r in tl if r["label"].startswith("ext")],
    }
    for sid, runs in sessions.items():
        tag = "session 1 (150-op tests)" if sid == "s1" else "session 2 (extra experiments)"
        mysql = [r for r in runs if r["label"].startswith(("mysql", "ext-mysql"))]
        ddb = [r for r in runs if r["label"].startswith(("dynamodb", "ext-dynamodb"))]
        ms, me = window(mysql)
        ds, de = window(ddb)
        alls, alle = window(runs)
        render(f"{sid}_rds_cpu", f"RDS CPUUtilization, {tag}",
               [["AWS/RDS", "CPUUtilization", *RDS, {"label": "CPU average"}],
                ["...", {"stat": "Maximum", "label": "CPU max"}]], mysql, ms, me, "%")
        render(f"{sid}_rds_connections", f"RDS DatabaseConnections, {tag}",
               [["AWS/RDS", "DatabaseConnections", *RDS, {"stat": "Maximum", "label": "connections (max)"}]],
               mysql, ms, me, "connections")
        render(f"{sid}_ecs_cpu", f"ECS service CPUUtilization (% of 0.25 vCPU), {tag}",
               [["AWS/ECS", "CPUUtilization", *ECS, {"label": "average"}],
                ["...", {"stat": "Maximum", "label": "max"}]], runs, alls, alle, "%")
        render(f"{sid}_ddb_latency", f"DynamoDB SuccessfulRequestLatency (server side), {tag}",
               [["AWS/DynamoDB", "SuccessfulRequestLatency", *TABLE, "Operation", op, {"label": op}]
                for op in ("GetItem", "PutItem", "UpdateItem", "Query")], ddb, ds, de, "ms")
        render(f"{sid}_ddb_capacity", f"DynamoDB consumed capacity per minute, {tag}",
               [["AWS/DynamoDB", "ConsumedReadCapacityUnits", *TABLE, {"stat": "Sum", "label": "RCU"}],
                ["AWS/DynamoDB", "ConsumedWriteCapacityUnits", *TABLE, {"stat": "Sum", "label": "WCU"}]],
               ddb, ds, de, "units / minute")
        render(f"{sid}_ddb_throttles", f"DynamoDB throttling, {tag} (empty = zero)",
               [["AWS/DynamoDB", "ThrottledRequests", *TABLE, "Operation", op, {"stat": "Sum", "label": f"throttled {op}"}]
                for op in ("GetItem", "PutItem", "UpdateItem")] +
               [["AWS/DynamoDB", "WriteThrottleEvents", *TABLE, {"stat": "Sum", "label": "write throttle events"}],
                ["AWS/DynamoDB", "ReadThrottleEvents", *TABLE, {"stat": "Sum", "label": "read throttle events"}]],
               ddb, ds, de, "count")


if __name__ == "__main__":
    main()
