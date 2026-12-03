# HW10: Distributed databases using replication

A 5-node in-memory key/value store in Go, in two flavours:

- **Leader-Follower** with configurable W/R: (5,1), (1,5) and (3,3).
- **Leaderless** with W = N = 5 and R = 1. Any node coordinates writes.

Both come from one binary, `kvnode`, configured by env (`NODE_ID`, `ROLE=leader|follower|leaderless`, `PORT`, `PEERS`, `LEADER_URL`). The report is at [`report/hw10_report.pdf`](report/hw10_report.pdf). The TurboQuant write-up (Part I) is at [`docs/turboquant_scalability.pdf`](docs/turboquant_scalability.pdf). Interview notes are in [`notes/handover.md`](notes/handover.md).

## Layout

```
cmd/kvnode          node binary            cmd/loadtest   closed-loop load generator
internal/store      map + RWMutex, apply-if-newer
internal/version    (counter, node) versions, LWW tie-break
internal/cluster    sequential replication loop, parallel quorum read, broadcast
internal/api        HTTP handlers for all three roles
internal/api/cluster_test.go  section D tests on 5 in-process nodes (go test ./...)
tests/integration   cluster tests (build tag: integration)
deploy/             docker compose: LF on :8081-8085, leaderless on :8091-8095
terraform/          6 x t3.micro, default VPC, fixed private IPs
scripts/            run_matrix.sh, aws_up.sh / aws_run.sh / aws_down.sh, md2pdf.py
analysis/plot.py    staleness + figures + tables
results/{local,aws} test output, JSON summaries, gzipped op logs, tables.md, summary.csv
```

## API

| Endpoint | Notes |
|---|---|
| `POST /set {"key","value"}` | 201 `{"key","version"}`. 400 for an empty key or missing value. Followers return 421 with the leader URL. 503 if W acks can't be reached. |
| `GET /get?key=` | 200 `{"key","value","version"}` or 404. Uses R (503 if fewer than R nodes answer). |
| `GET /local_read?key=` | This node's own copy, no coordination, no sleep (for tests). |
| `GET/POST /config {"w","r"}` | Sets W/R and propagates them to all peers. Requires 1 ≤ w, r ≤ N. |
| `POST /reset` | Clears every node. |
| `GET /health` | Role, W/R, key count, background replication failures. |
| `/internal/replicate`, `/internal/read`, `/internal/config`, `/internal/reset` | Node-to-node only. |

Delays follow the spec: a replica sleeps 100 ms before applying. The coordinator sleeps 200 ms after each ack before contacting the next peer. Peers are contacted sequentially in a fixed order. `/internal/read` sleeps 50 ms.

## Run locally

```bash
make test-unit          # gofmt, go vet, unit tests
make up                 # builds the image, starts both clusters at once
make test-integration   # -> results/local/tests.txt
make matrix-local       # 16 x 10 s runs (pipeline check) -> results/local/
make venv && .venv/bin/python analysis/plot.py results/local /tmp/figs
make down
```

## Run on AWS (one session, about 45 min of uptime)

```bash
make aws-up      # terraform apply (key, SG, 6 instances) while the amd64 image builds
make aws-run     # ship image, LF tests + 12 runs, restart as leaderless, tests + 4 runs, pull results
make aws-down    # terraform destroy + leftover check (safe to run any time)
make plots report   # also: .venv/bin/python analysis/model.py results/aws
```

If a session gets interrupted, `CONFIGS="1:5" RATIOS="0.90" scripts/aws_resume.sh` re-runs only the missing runs and then the leaderless part. I needed this once, when the leader went down. `aws_common.sh` also raises `nf_conntrack_max` on each node, because the 7,680-entry default on t3.micro drops SYNs under load.

SSH is open only to the caller's IP. Port 8080 is open only inside the security group. The load tester runs on a sixth instance in the same subnet. Each instance shuts itself down (and terminates) after 150 minutes as a safety net.
