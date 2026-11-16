#!/usr/bin/env python3
"""Helpers for the AWS test session.

    scripts/aws_run.py ip                         # print API task private/public IP
    scripts/aws_run.py wait-backend mysql         # wait until /health reports that backend
    scripts/aws_run.py load OUT.json LABEL        # run tests/load_test.py in the VPC
    scripts/aws_run.py consistency OUT.json LABEL [extra args] # run tests/consistency_test.py in the VPC
    scripts/aws_run.py wait-backend dynamodb:counter   # also wait for a specific ID_MODE
    scripts/aws_run.py exp KIND OUT.json SCRIPT [args] # any tests/*.py that emits OUTPUT chunks

Tests run as a one-off Fargate task (the runner image) in the same subnets
and security group as the API, and print their results to stdout. This
script waits for the task to stop, reads its CloudWatch log stream, and
rebuilds the JSON file locally. Every run's start/end time is appended to
results/aws_timeline.json so CloudWatch metrics can be pulled per window.
"""
import json
import os
import subprocess
import sys
import time
import urllib.request
from datetime import datetime, timezone

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
TIMELINE = os.path.join(ROOT, "results", "aws_timeline.json")


def aws(*args):
    out = subprocess.check_output(["aws", *args, "--output", "json"])
    return json.loads(out) if out.strip() else {}


def tf_outputs():
    raw = subprocess.check_output(["terraform", f"-chdir={ROOT}/terraform", "output", "-json"])
    return {k: v["value"] for k, v in json.loads(raw).items()}


def now():
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def api_ips(tf):
    arns = aws("ecs", "list-tasks", "--cluster", tf["ecs_cluster_name"],
               "--service-name", tf["ecs_service_name"], "--desired-status", "RUNNING")["taskArns"]
    if not arns:
        return None, None
    task = aws("ecs", "describe-tasks", "--cluster", tf["ecs_cluster_name"], "--tasks", *arns)["tasks"][0]
    if task["lastStatus"] != "RUNNING":
        return None, None
    details = {d["name"]: d["value"] for a in task["attachments"] for d in a["details"]}
    eni = details["networkInterfaceId"]
    ni = aws("ec2", "describe-network-interfaces", "--network-interface-ids", eni)["NetworkInterfaces"][0]
    return details["privateIPv4Address"], ni.get("Association", {}).get("PublicIp")


def wait_backend(tf, backend, timeout=600):
    deadline = time.time() + timeout
    while time.time() < deadline:
        priv, pub = api_ips(tf)
        if pub:
            try:
                with urllib.request.urlopen(f"http://{pub}:8080/health", timeout=5) as r:
                    body = json.loads(r.read())
                want_backend, _, want_mode = backend.partition(":")
                if (body.get("backend") == want_backend and body.get("status") == "ok"
                        and (not want_mode or body.get("id_mode") == want_mode)):
                    print(f"healthy: backend={backend} private={priv} public={pub}")
                    return priv, pub
            except Exception:
                pass
        time.sleep(5)
    sys.exit(f"timed out waiting for backend {backend}")


def log_lines(group, stream):
    lines, token = [], None
    while True:
        args = ["logs", "get-log-events", "--log-group-name", group, "--log-stream-name", stream, "--start-from-head"]
        if token:
            args += ["--next-token", token]
        page = aws(*args)
        lines += [e["message"] for e in page["events"]]
        if page.get("nextForwardToken") == token:
            return lines
        token = page["nextForwardToken"]


def run_runner(tf, command, label, kind):
    priv, _ = api_ips(tf)
    if not priv:
        sys.exit("API task not running")
    cmd = [c.replace("{API}", f"http://{priv}:8080") for c in command]
    netcfg = {"awsvpcConfiguration": {"subnets": tf["public_subnet_ids"],
                                      "securityGroups": [tf["ecs_security_group_id"]],
                                      "assignPublicIp": "ENABLED"}}
    overrides = {"containerOverrides": [{"name": "runner", "command": cmd}]}
    started = now()
    task = aws("ecs", "run-task", "--cluster", tf["ecs_cluster_name"], "--launch-type", "FARGATE",
               "--task-definition", tf["runner_task_family"], "--count", "1",
               "--network-configuration", json.dumps(netcfg), "--overrides", json.dumps(overrides))
    if task.get("failures"):
        sys.exit(f"run-task failed: {task['failures']}")
    arn = task["tasks"][0]["taskArn"]
    task_id = arn.rsplit("/", 1)[1]
    print(f"runner task {task_id} started for {kind}/{label} against {priv}", flush=True)
    subprocess.check_call(["aws", "ecs", "wait", "tasks-stopped", "--cluster", tf["ecs_cluster_name"], "--tasks", arn])
    desc = aws("ecs", "describe-tasks", "--cluster", tf["ecs_cluster_name"], "--tasks", arn)["tasks"][0]
    exit_code = desc["containers"][0].get("exitCode")
    lines = log_lines(tf["log_group_name"], f"runner/runner/{task_id}")
    entry = {"kind": kind, "label": label, "runner_task": task_id, "api_private_ip": priv,
             "task_started_at": desc.get("startedAt"), "task_stopped_at": desc.get("stoppedAt"),
             "requested_at": started, "finished_at": now(), "exit_code": exit_code}
    os.makedirs(os.path.dirname(TIMELINE), exist_ok=True)
    timeline = json.load(open(TIMELINE)) if os.path.exists(TIMELINE) else []
    timeline.append(entry)
    json.dump(timeline, open(TIMELINE, "w"), indent=2, default=str)
    if exit_code != 0:
        print("\n".join(lines[-30:]))
        sys.exit(f"runner exited with {exit_code}: {desc.get('stoppedReason')}")
    return lines


def main():
    if len(sys.argv) < 2:
        sys.exit(__doc__)
    tf = tf_outputs()
    cmd = sys.argv[1]
    if cmd == "ip":
        print(api_ips(tf))
    elif cmd == "wait-backend":
        wait_backend(tf, sys.argv[2])
    elif cmd == "load":
        out, label = sys.argv[2], sys.argv[3]
        lines = run_runner(tf, ["/tests/load_test.py", "{API}", "/tmp/out.json", "--emit-stdout"], label, "load")
        recs = [json.loads(l[len("RESULT "):]) for l in lines if l.startswith("RESULT ")]
        summary = [l for l in lines if l.startswith("SUMMARY ")]
        json.dump(recs, open(out, "w"), indent=2)
        print(f"wrote {len(recs)} records to {out}")
        if summary:
            print(summary[-1])
    elif cmd == "consistency":
        out, label = sys.argv[2], sys.argv[3]
        lines = run_runner(tf, ["/tests/consistency_test.py", "{API}", "/tmp/out.json", "--label", label,
                                "--emit-stdout", *sys.argv[4:]], label, "consistency")
        blob = [l for l in lines if l.startswith("CONSISTENCY ")]
        if not blob:
            print("\n".join(lines[-30:]))
            sys.exit("no CONSISTENCY line found in logs")
        json.dump(json.loads(blob[-1][len("CONSISTENCY "):]), open(out, "w"), indent=2)
        print(f"wrote {out}")
    elif cmd == "exp":
        kind, out, script = sys.argv[2], sys.argv[3], sys.argv[4]
        lines = run_runner(tf, [f"/tests/{script}", "{API}", "/tmp/out.json", "--emit-stdout", *sys.argv[5:]],
                           kind, kind)
        chunks = {}
        for l in lines:
            if l.startswith("OUTPUT "):
                head, _, body = l[len("OUTPUT "):].partition(" ")
                i, n = map(int, head.split("/"))
                chunks[i] = body
        if not chunks or len(chunks) != n:
            print("\n".join(lines[-30:]))
            sys.exit(f"missing OUTPUT chunks: got {len(chunks)}")
        obj = json.loads("".join(chunks[i] for i in sorted(chunks)))
        os.makedirs(os.path.dirname(os.path.abspath(out)), exist_ok=True)
        json.dump(obj, open(out, "w"), indent=2)
        for l in lines:
            if not l.startswith("OUTPUT "):
                print("  " + l)
        print(f"wrote {out}")
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main()
