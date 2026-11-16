# Implementation journey

Problems in the order I hit them: what broke, why, and what I did about it. Times are 2026-11-16 UTC.

## 0. Old homework still running and billing

**What:** The first leftover check found three running t2.micro instances: two from HW2's Terraform (`terraform-created-instance-:)` and `-2`) and the HW1b instance I'd made by hand in the console. All three had launch times from *this* session. Learner Lab restarts stopped instances whenever a new lab session starts, so they'd been quietly turning back on every time I opened the lab.

**Fix:** `terraform destroy` in `hw02/` (2 instances + 1 security group). The HW1b instance had no state file, so I terminated it with `aws ec2 terminate-instances`. No RDS, DynamoDB, ALB, NAT, EIP or ECR leftovers. Lesson: "stopped" isn't "gone" in Learner Lab. Destroy, don't stop.

## 1. HW5 didn't actually have shopping carts

**What:** My HW5 service (`CS6650_2b_demo/`) only implemented the two Product endpoints, with an in-memory map. The OpenAPI spec has POST /shopping-carts and POST /shopping-carts/{id}/items but no GET for a cart.

**Fix:** I wrote the cart endpoints from scratch in HW8, kept the same stack (Go + Gin, the Error schema, the default-VPC/LabRole Terraform layout), and defined the GET response myself. For the "Week 5 vs MySQL" comparison, I added a `memory` backend written the same way as HW5 (a map behind a `sync.RWMutex`). So the in-memory numbers are "HW5-style storage behind the same cart API", not literally the HW5 binary, which never had carts.

## 2. Learner Lab won't let me create IAM roles

**What:** I wanted a task role with access to just the one DynamoDB table. `aws iam create-role` → `AccessDenied ... not authorized to perform: iam:CreateRole`.

**Fix:** The tasks use the shared `LabRole`, same as HW5. I still wrote the least-privilege policy as an `aws_iam_policy_document` data source in `terraform/iam.tf` (renders, creates nothing) and output its JSON, so the intended permissions are on paper. I'd attach that policy in a normal account.

## 3. My laptop's disk filled up mid-build

**What:** The first `docker compose up --build` pulled MySQL 8.0, DynamoDB Local and the Go builder. The Mac ended up with 121 MB free. Docker's VM disk went read-only (`write /var/lib/docker/...: read-only file system`), the next curl batch failed with `no space left on device`, and even shell commands couldn't start.

**Fix:** Cleared regenerable caches (pip 1.2 GB, Homebrew 1.5 GB, Go build cache 334 MB), then fully restarted Docker Desktop, since the VM stays read-only until it restarts. About 12 GB free afterwards and everything came back. Lesson: check `df -h` before pulling a pile of images.

## 4. Startup races with the databases

**What (MySQL):** The app container started before MySQL accepted connections: `dial tcp ...:3306: connect: connection refused`. I'd planned for this. The HTTP server comes up immediately and `initLoop` retries the schema with backoff (1, 2, 4 s...), and until then every endpoint returns 503. The smoke test I ran during that window got 503s, which is how I knew it worked. Ready about 8 s after start locally. On RDS, the schema applied on the very first try, because Terraform only creates the service after RDS is available.

**What (DynamoDB Local):** The DynamoDB container *crashed* instead: `init dynamodb backend: create table: ... exceeded maximum number of attempts, 5 ... connection refused`. The table-creation call ran before DynamoDB Local was listening, and I'd made that error fatal.

**Fix:** `ensureTable` now retries every 2 s for up to a minute. That code only runs locally (`DDB_CREATE_TABLE=true`); on AWS, Terraform owns the table.

## 5. Docker build context was ~1 GB

**What:** Building the test-runner image hung for 5+ minutes. There was no `.dockerignore`, so the build context was all of `hw08/`, including `.venv/` (136 MB) and `terraform/.terraform/` (the AWS provider binary is several hundred MB).

**Fix:** A whitelist `.dockerignore` (`*`, then `!src/ !db/ !tests/`). The build went down to ~37 s, mostly the base image pull.

## 6. Measuring from my laptop would have measured my Wi-Fi

**What:** Locally, the whole 150-op test took 0.14 s (around 1 ms per op). On AWS, a request from Boston to us-east-1 carries ~20–30 ms of round trip plus jitter. That would bury the 1–5 ms differences between databases.

**Fix:** The test scripts use only the Python stdlib and ship in a tiny runner image. `scripts/aws_run.py` launches them as a one-off Fargate task in the same subnet/security group as the API (the SG has a self-referencing rule on 8080), waits for the task to stop, and rebuilds the JSON from its CloudWatch log stream (`RESULT {...}` lines). It also records each run's start/stop in `results/aws_timeline.json`, which later drives the metric windows and the shading on the CloudWatch charts.

## 7. Small stuff

- My zsh loop `for p in "8081 mysql" ...; set -- $p` didn't word-split (zsh isn't bash), so the load test got `http://localhost:8081 mysql` as the URL and crashed. That was my shell loop, not the script.
- `scripts/*.sh` weren't executable on the first AWS step (`permission denied`). Fixed with chmod and `git update-index --chmod=+x`.
- macOS has no `timeout` command, which I'd used to wrap the health wait. The wait loop already has its own 10-minute deadline, so I just dropped it.
- `git commit` looked like it hung because `git maintenance --auto` kicked off a background gc on this repo, which has big zips in history. The commit itself had already finished.

## 8. Consistency tests: I expected to see stale reads and didn't

**What:** Locally I saw 0 stale reads, which was expected: DynamoDB Local is one process with no replicas, so it *can't* serve a stale read. I assumed AWS would show at least a few with `ConsistentRead=false`. The standard run (100 iterations per scenario per mode, 10 concurrent rounds) showed **0 stale reads** for DynamoDB too.

**What I did:** Rather than call it done after 100 samples, I ran an extended probe (500 iterations per scenario, 30 rounds of 10 concurrent writers + 1 reader; 7,190 requests). Still 0. Across both runs that's 1,240 immediate reads after a write, plus 800 reads polled during concurrent writes, all eventually consistent, and none were stale, went backwards, or lost an update.

**Why I think so:** DynamoDB acknowledges a write once 2 of 3 replicas have it, and an eventually consistent read hits one of the 3 at random. So a stale read needs (a) landing on the one lagging replica and (b) that replica still being behind. In my setup the next read only starts after the write's full HTTP response has come back to the runner and a new request has gone out, around 2–3 ms later. Replication within a region apparently finishes faster than that nearly every time. I can't prove the lag is never zero. What I can say is that in ~2,000 tries, at the request rate a real shopper generates, I couldn't catch it. I'm reporting that rather than inventing an effect.

## 9. AWS session timeline

| Step | UTC | Notes |
|---|---|---|
| ECR repos + image push | 04:25 | `-target` apply first so the service could pull on first start |
| Full apply | 04:27 → 04:33 | RDS took 5m38s; everything else under 20 s |
| MySQL healthy, smoke test, load test | 04:34 → 04:35 | 150/150 OK, 0.79 s wall clock |
| MySQL consistency | 04:36 | 1,870 requests, 0 anomalies |
| Switch to memory, load test | 04:38 → 04:39 | ~1 min task replacement |
| Switch to DynamoDB, load test | 04:41 | 150/150 OK, 0.74 s |
| DynamoDB consistency + extended | 04:42 → 04:44 | 1,870 + 7,190 requests, 0 anomalies |
| Service scaled to 0, metrics pulled | 04:45 → 04:46 | |
| `terraform destroy` | 04:46 → 04:51 | 22 destroyed; CLI check found nothing left |

Total time with anything running in AWS: about **26 minutes** (04:25 → 04:51). RDS existed for about 22 of them.

## 10. Things I noticed in the numbers and had to think about

- **The first request of every run is slow:** 23 ms (MySQL), 95 ms (DynamoDB), 100 ms (in-memory). The in-memory backend has no database at all, so most of this has to be first-connection cost from a freshly started runner task (TCP setup, the first Python call path, the service's first request), not the DB. DynamoDB's first call also pays for the SDK fetching task credentials and opening a TLS connection. I left those requests in the official numbers and added a "without the first request" sensitivity table.
- **One 57 ms MySQL add_items** (the 2nd add of the run, everything around it ~7 ms). I can't pin it down from the data I have. Candidates are the first execution of the upsert on that connection, or a commit waiting on a storage flush. It's a single sample, and it drives most of MySQL's P99.
- **The MySQL pool had 10 connections open at 04:37,** right after the consistency test finished. The 10 concurrent writers had grown the pool, `MaxIdleConns=10` kept them, and they would have been closed after `ConnMaxIdleTime` (1 min). Here the count dropped to 0 because the task was replaced for the memory run. During the sequential load test it was exactly 1 connection, the whole time.
- **The ECS task hit 93% CPU (1-minute max)** during the extended DynamoDB probe (7,190 requests in ~24 s on 0.25 vCPU). DynamoDB itself reported no throttling and 1–4 ms average server latency, so the first thing that would saturate under real load is my app tier, not either database.

## What I'd do differently

- Add a pool-stats endpoint (`db.Stats()`: open/in-use/idle/wait count) before going to AWS. The RDS DatabaseConnections metric is 1-minute resolution and only shows the server side.
- Run each load test 3 times and report the spread. With 50 samples per operation, one outlier moves P99 a lot (see the 57 ms add).
- Put a `.dockerignore` in on day one.

# Round 2: the extra experiments

After submitting the first version I compared the report against the spec line by line and found five gaps: no concurrency beyond 10 writers, no app-side pool data, no 50-item cart on AWS, no real partition-key comparison, and consistency only measured across an HTTP round trip. This part is what happened while closing them.

## 11. Git hung on my own repo

**What:** `git log`, `git fetch` and `git merge-base` sat forever at 0% CPU. The repo lives under `~/Documents`, which macOS syncs to iCloud Drive, and iCloud had evicted 223 loose objects in `.git/objects` to save disk space (`ls -lO` shows them as `dataless`). Reading one blocks until iCloud downloads it, and `brctl download` didn't bring them back.

**Fix:** I cloned the repo fresh into `~/dev/` (not synced) and copied the HW8 files into `hw08/` there. All the work since then happens in that clone. Lesson: a git repo doesn't belong in an iCloud-synced folder.

## 12. The lab session ran out in the middle of the AWS run

**What:** The second session started at 07:31 UTC. The MySQL ramp, the MySQL history test, the DynamoDB ramp and the DynamoDB history test all finished. Then the runner task for the consistency probe started, and the next `ecs describe-tasks` came back `AccessDeniedException ... explicit deny ... voc-cancel-cred`. Learner Lab sessions last 4 hours, and I'd started this one for the first session at about 03:50 UTC, so it expired at about 07:50, in the middle of my run. Every call was denied after that, including the ones `terraform destroy` needs. RDS, the table, the ECS service and the ECR repos all kept existing while I couldn't touch them.

**Fix:** Restart the lab, paste the new credentials, and resume from the probe with `scripts/extra_session_resume.sh`. It re-applies the DynamoDB config, because the task might have been replaced while the lab was down. The finished results were already on disk, since `aws_run.py` writes each file as soon as its runner task stops. Lesson: check how much lab time is left *before* `terraform apply`, and start a fresh lab session for any run longer than a few minutes.

## 13. Second AWS session timeline

| Step | UTC | Notes |
|---|---|---|
| ECR repos + image push, full apply | 07:31 → 07:37 | RDS took 5m06s this time |
| MySQL ramp (with pool 10 / 40 re-runs) | 07:38 → 07:41 | 0 HTTP errors |
| MySQL customer history | 07:41 → 07:42 | |
| Switch to DynamoDB, ramp | 07:43 → 07:46 | |
| DynamoDB customer history | 07:46 → 07:47 | |
| Probe runner started, credentials cancelled | ~07:47 | everything denied, resources idle |
| New lab session, resume script | 08:12 | same task still running, apply was a no-op |
| Probe, random bursts, switch to counter, counter bursts | 08:12 → 08:20 | |
| Metrics pulled, `terraform destroy` | 08:24 → 08:28 | 22 destroyed, CLI check clean (`results/aws_extra/teardown_verification.txt`) |

Total with anything in AWS: about **57 minutes** (07:31 → 08:28). RDS existed for about 55 of them, and about 25 of those were the dead time while the credentials were cancelled. Across both sessions, AWS resources were up for about 83 minutes in total.

## 14. Things in the second round's numbers I had to think about

- **Every level of both ramps ran at the CPU quota.** The API's own CPU counter showed 24–25% of one core from 10 sessions upward, which is all of a 0.25 vCPU task. CloudWatch's ECS CPUUtilization (1-minute max) said 99.3–99.5%. Meanwhile RDS CPU peaked at 22.5% and DynamoDB's server-side latency stayed at 0.8–1.7 ms for GetItem. So the "database comparison" under load is really a comparison of how much app-task CPU each client library burns per call.
- **Latency comes in ~100 ms steps.** The create-latency CDFs have flat shelves just under 100, 200 and 300 ms, and the P99s at 10 sessions sit at 52–87 ms on both databases. That's what Linux CPU quotas look like: a task over its quota gets paused until the next 100 ms period. I can't see the throttle counter from inside Fargate, so this is inference, but it fits all of the data.
- **My ramp "errors" weren't errors.** The DynamoDB ramp reported 1, 2, 0 and 5 failed GETs, but every response was a 200. The test counts a GET as failed when the cart has the wrong number of items. These were stale eventually consistent reads: the first ones I ever caught over HTTP, and they only appeared under load.
- **The probe finally saw staleness, and inserts were worse than updates:** 27/3000 for brand-new items vs 3/3000 for updates, all converged within 16 ms, and 0 with strong reads. I don't know why new keys lag more often. I'm reporting it, not explaining it.
- **The pool churned connections.** `max_idle_closed` jumped by 378 in the 25-session level alone. In-use bounced between 10 and 20, and every connection returned while 10 were already idle got closed, then reopened a moment later. The server-side `Connections` counter went from 27 to 447 over the ramp. MaxIdle below MaxOpen is fine for bursty traffic and wasteful under steady load.
- **Counter ids didn't throttle at all.** I expected throttles. But the counter item only took about 320 writes/s, under DynamoDB's documented 1,000 writes/s per partition, because my CPU-bound task couldn't push more. The slowdown came from doing two calls per create on a task that was already out of CPU.
