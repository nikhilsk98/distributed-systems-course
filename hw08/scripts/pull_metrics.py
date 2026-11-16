#!/usr/bin/env python3
"""Pull CloudWatch metrics for the test windows into metrics/<db>/*.json.

    scripts/pull_metrics.py mysql
    scripts/pull_metrics.py dynamodb
    scripts/pull_metrics.py mysql ext-mysql metrics/extra/mysql     # extra experiments

The window is taken from results/aws_timeline.json: from 3 minutes before
the first run with that label until 5 minutes after the last one (metrics
are 1-minute datapoints and arrive a little late). Each metric is saved as
the raw get-metric-data response so nothing is lost or reshaped.
"""
import json
import os
import subprocess
import sys
from datetime import datetime, timedelta

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def tf_outputs():
    raw = subprocess.check_output(["terraform", f"-chdir={ROOT}/terraform", "output", "-json"])
    return {k: v["value"] for k, v in json.loads(raw).items()}


def parse(ts):
    return datetime.fromisoformat(ts.replace("Z", "+00:00"))


def window(label):
    tl = json.load(open(os.path.join(ROOT, "results", "aws_timeline.json")))
    runs = [r for r in tl if r["label"].startswith(label)]
    if not runs:
        sys.exit(f"no runs labelled {label} in timeline")
    start = min(parse(r["requested_at"]) for r in runs) - timedelta(minutes=3)
    end = max(parse(r["finished_at"]) for r in runs) + timedelta(minutes=5)
    return start, end


def query(qid, namespace, metric, dims, stat, period=60):
    return {"Id": qid, "ReturnData": True, "MetricStat": {
        "Metric": {"Namespace": namespace, "MetricName": metric,
                   "Dimensions": [{"Name": k, "Value": v} for k, v in dims.items()]},
        "Period": period, "Stat": stat}}


def fetch(queries, start, end):
    out = subprocess.check_output([
        "aws", "cloudwatch", "get-metric-data", "--output", "json",
        "--start-time", start.isoformat(), "--end-time", end.isoformat(),
        "--metric-data-queries", json.dumps(queries)])
    return json.loads(out)


def main():
    db = sys.argv[1]
    label = sys.argv[2] if len(sys.argv) > 2 else db
    tf = tf_outputs()
    start, end = window(label)
    outdir = os.path.join(ROOT, sys.argv[3]) if len(sys.argv) > 3 else os.path.join(ROOT, "metrics", db)
    os.makedirs(outdir, exist_ok=True)
    ecs = {"ClusterName": tf["ecs_cluster_name"], "ServiceName": tf["ecs_service_name"]}

    groups = {
        "ecs_cpu_memory": [
            query("ecs_cpu_avg", "AWS/ECS", "CPUUtilization", ecs, "Average"),
            query("ecs_cpu_max", "AWS/ECS", "CPUUtilization", ecs, "Maximum"),
            query("ecs_mem_avg", "AWS/ECS", "MemoryUtilization", ecs, "Average"),
        ],
    }
    if db == "mysql":
        rds = {"DBInstanceIdentifier": tf["rds_identifier"]}
        groups.update({
            "rds_cpu": [query("cpu_avg", "AWS/RDS", "CPUUtilization", rds, "Average"),
                        query("cpu_max", "AWS/RDS", "CPUUtilization", rds, "Maximum")],
            "rds_connections": [query("conn_avg", "AWS/RDS", "DatabaseConnections", rds, "Average"),
                                query("conn_max", "AWS/RDS", "DatabaseConnections", rds, "Maximum")],
            "rds_iops": [query("read_iops", "AWS/RDS", "ReadIOPS", rds, "Average"),
                         query("write_iops", "AWS/RDS", "WriteIOPS", rds, "Average")],
            "rds_latency": [query("read_latency", "AWS/RDS", "ReadLatency", rds, "Average"),
                            query("write_latency", "AWS/RDS", "WriteLatency", rds, "Average")],
            "rds_memory": [query("freeable_memory", "AWS/RDS", "FreeableMemory", rds, "Average")],
        })
    else:
        table = tf["dynamodb_table_name"]
        t = {"TableName": table}
        ops = ["GetItem", "PutItem", "UpdateItem"] + (["Query"] if len(sys.argv) > 2 else [])
        groups.update({
            "ddb_latency": [query(f"lat_{o.lower()}_avg", "AWS/DynamoDB", "SuccessfulRequestLatency",
                                  {**t, "Operation": o}, "Average") for o in ops] +
                           [query(f"lat_{o.lower()}_max", "AWS/DynamoDB", "SuccessfulRequestLatency",
                                  {**t, "Operation": o}, "Maximum") for o in ops],
            "ddb_request_count": [query(f"count_{o.lower()}", "AWS/DynamoDB", "SuccessfulRequestLatency",
                                        {**t, "Operation": o}, "SampleCount") for o in ops],
            "ddb_consumed_capacity": [query("rcu", "AWS/DynamoDB", "ConsumedReadCapacityUnits", t, "Sum"),
                                      query("wcu", "AWS/DynamoDB", "ConsumedWriteCapacityUnits", t, "Sum")],
            "ddb_throttles": [query(f"throttled_{o.lower()}", "AWS/DynamoDB", "ThrottledRequests",
                                    {**t, "Operation": o}, "Sum") for o in ops] +
                             [query("read_throttle_events", "AWS/DynamoDB", "ReadThrottleEvents", t, "Sum"),
                              query("write_throttle_events", "AWS/DynamoDB", "WriteThrottleEvents", t, "Sum")],
            # UserErrors is account+region level (no TableName dimension).
            "ddb_errors": [query("user_errors", "AWS/DynamoDB", "UserErrors", {}, "Sum")] +
                          [query(f"system_errors_{o.lower()}", "AWS/DynamoDB", "SystemErrors",
                                 {**t, "Operation": o}, "Sum") for o in ops] +
                          [query(f"conditional_check_failed", "AWS/DynamoDB", "ConditionalCheckFailedRequests",
                                 t, "Sum")],
        })

    for name, qs in groups.items():
        data = fetch(qs, start, end)
        data["_window"] = {"start": start.isoformat(), "end": end.isoformat()}
        path = os.path.join(outdir, f"{name}.json")
        json.dump(data, open(path, "w"), indent=2, default=str)
        pts = {r["Id"]: len(r["Values"]) for r in data["MetricDataResults"]}
        print(f"{path}: {pts}")


if __name__ == "__main__":
    main()
