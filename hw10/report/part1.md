# HW10: Distributed Databases using Replication

**Nikhil Shivakumar**, CS6650 Building Scalable Distributed Systems, Fall 2026.
Repo: <https://github.com/nikhilsk98/distributed-systems-course/tree/main/hw10>

## 1. Overview

I built a 5-node in-memory key/value store in Go in two variants: **Leader-Follower** with tunable W/R, run as (5,1), (1,5), and (3,3), and **Leaderless** with W = N = 5 and R = 1. Both use the replication delays from the spec. I tested each with unit tests and with integration tests against live clusters. Then I load-tested all 4 configs at 4 write ratios (16 runs) on six EC2 t3.micro instances in one subnet: 5 DB nodes and an in-VPC load tester. Staleness was computed exactly from per-request logs.

## 2. System design

**One binary, three roles.** `kvnode` reads `NODE_ID`, `ROLE` (leader | follower | leaderless), `PORT`, `PEERS` (an `id=url` list of the other nodes), and `LEADER_URL`. The roles differ only in who accepts `/set`. The store, the replication loop, and the read path are shared code.

**Store and versions.** Each node holds a `map[string]Entry{Value, Version}` behind a `sync.RWMutex`. A version is a pair `(counter, node)` compared lexicographically. Incoming replicated updates are **applied only if strictly newer**. That makes asynchronous, out-of-order, and duplicate replication safe: a key can never move backwards. A coordinator assigns a version with `WriteNew`, which reads the current counter, adds 1, and stores the value under a single lock. In Leader-Follower only the leader writes, so this gives per-key monotonically increasing integers. In Leaderless each coordinator picks *its* local counter + 1, and ties between concurrent coordinators are broken by node id, so every replica converges on the same winner (last-writer-wins). The limit: with truly concurrent writes, the losing update is silently lost. With no vector clocks, we can't detect that two writes were concurrent or keep both as siblings.

**API.** `POST /set {"key","value"}` returns 201 `{"key","version"}`. An empty key or a missing value returns 400, while an empty string value is accepted. `GET /get?key=` returns 200 `{"key","value","version"}` or 404. A follower receiving `/set` returns **421** with the leader URL. Test and ops endpoints are `/local_read` (this node's copy, no coordination), `/config` (sets W/R and broadcasts them to every node, validating 1 ≤ R, W ≤ 5), `/reset` (cluster-wide clear), and `/health`. Internal endpoints are `/internal/replicate`, `/internal/read`, `/internal/config`, and `/internal/reset`.

**Write path (leader, or leaderless coordinator).** (1) Assign the version and (2) write locally, all under the lock. That counts as 1 ack. (3) A single goroutine contacts the peers **sequentially in a fixed order**. Each peer sleeps 100 ms, applies the update, and acks. The coordinator then sleeps 200 ms before the next peer. (4) As soon as W acks exist, the goroutine signals the handler, which returns 201. (5) The same goroutine finishes the remaining peers in the background, still with the sleeps. The expected client-visible latency is:

| W | path to the W-th ack | expected |
|---|---|---|
| 1 | local write only | ≈ 0 ms |
| 3 | 100 + 200 + 100 | ≈ 400 ms |
| 5 | 4 × 100 + 3 × 200 (no sleep after the last ack) | ≈ 1000 ms |

Leaderless always uses W = 5, so every write takes about 1000 ms. The full replication tail, the time until the last follower has the value, is also about 1000 ms for every W. That tail is the inconsistency window.

**Read path (any node can be the read coordinator).** With R = 1, a node returns its local value with no sleep. With R > 1, it reads locally and queries R-1 randomly chosen other nodes **in parallel** through `/internal/read`. Each of those sleeps 50 ms. It returns the highest version. If fewer than R nodes answer, it returns 503. All three LF configs satisfy W + R > N, so any follower-coordinated read overlaps the acked write set. A **leader**-coordinated quorum read is strictly redundant: the leader already holds every acked value, so the extra peers can only report the same or older versions.

**Error handling.** Every peer call has a 2 s timeout. If W acks become unreachable (a peer errors or times out and too few peers remain), the write returns **503** immediately. Note that the leader and any earlier peers have *already applied* the value. There is no rollback, so 503 means "not guaranteed", not "not written". Background replication failures are logged and counted in `/health`. Quorum reads that collect fewer than R answers return 503.

**Admission control (the 800-slot cap).** The write coordinator holds a semaphore of `MAX_INFLIGHT` = 800 slots (a buffered channel). `/set` takes a slot *before* it assigns the version, and the replication goroutine gives it back only when the whole loop has finished, background tail included. When all 800 slots are taken, the next `/set` handler **blocks** until a slot frees up. That is backpressure, not shedding: no replication is ever dropped or skipped because of the cap, so a follower cannot permanently miss an update for this reason, and apply-if-newer is untouched. The cost shows up as client latency (the W=1/90% write p99 rose to 660 ms) instead of node failure. The test `TestAdmissionCapBlocksAndLosesNothing` pushes 200 W=1 writes from 20 clients through a 2-slot cap. It checks that in-flight never exceeds the cap, that the writes really waited (5.1 s instead of milliseconds), and that every follower ends with exactly the leader's latest version of every key. The cap protects the leader's sockets and memory, not correctness. What *can* still leave a follower behind is a peer call that errors or times out (counted in `background_failures`). There is no retry or anti-entropy, the same as before the cap. I added the cap after the AWS W=1/90% run brought the leader down (see §5).

**Delay interpretation.** The leader sleeps 200 ms after each follower message and before the next one. The W-th ack is returned to the client as soon as it arrives, so a trailing 200 ms sleep after the 4th follower would delay nothing anyone can observe. That gives the 0/400/1000 ms figures above. Followers sleep 100 ms in `/internal/replicate` before applying, and any node answering an `/internal/read` sleeps 50 ms. The leader's own `/get` never sleeps.

**AWS discoverability.** Terraform pins private IPs with `cidrhost(subnet_cidr, 10+i)`, so n1 to n5 are `172.31.16.10` to `.14` and the load tester is `.15`. Every `PEERS` list is therefore known before boot and passed to the container as an environment variable. There is no service discovery, load balancer, or registry. The image is built for linux/amd64, copied in with `docker save | gzip | scp`, and loaded on each node in parallel. Switching from Leader-Follower to Leaderless only restarts the containers with a different `ROLE` over SSH.

## 3. Methodology

**Environment.** 6 × t3.micro (2 vCPU burstable, 1 GiB) running Amazon Linux 2023 and Docker with host networking, in one default subnet in us-east-1a. The load generator runs on the sixth instance, so client-to-node RTTs are about 0.2-0.5 ms in-VPC instead of internet latency. SSH is limited to my IP, and port 8080 is open only inside the security group.

**Load generator.** A closed-loop Go client with 32 workers. Each worker picks read or write by the write ratio, sends the request, waits, logs it, and repeats. Routing: in LF, writes go to the leader and reads go to a uniformly random node out of all 5. In Leaderless, both go to a random node. Each run is a 5 s unrecorded warmup and then 45 s measured. Before every run the script calls `/config` and `/reset`, after a 1.5 s pause so the previous run's background replication can drain.

**Key generator, and why it forces same-key reads and writes to cluster in time.** Writes pick keys by Zipf (s = 1.1) over 1,000 keys. Reads, with probability p = 0.7, pick uniformly from a ring buffer of the **K = 20 most recently written keys**, pushed when the write is *sent*. Otherwise they also use Zipf. If writes arrive at rate λ_w, the buffer holds keys written in roughly the last K/λ_w seconds. With λ_w ≈ 31/s (the rate the 1-second W=5 writes allow across 32 workers), K/λ_w ≈ 0.65 s, which sits inside the 0-1.2 s replication window. At high write rates the buffer spans even less time: at about 800 writes/s (W=1 R=5 at 90%) it covers only about 25 ms, so locality gets tighter, not weaker, and the same-key clustering holds for every config. The Zipf skew adds a second effect: hot keys are written so often that almost any read of them follows a recent write. The bottom row of each distribution figure checks this empirically by plotting the gap from each read back to the latest earlier write of the same key, and from each write forward to the next read.

**Staleness, computed offline from the op log** (start, end, status, and version per request). Because it uses client-side timestamps for every op, it is exact under concurrency:

- **strict_stale**: a read returned version v even though a write to that key with version > v had been **acked before the read started**. This is a violation of reading acked writes. Since W + R > N in every config, the expected count is 0, so this is a correctness check.
- **window_stale**: not strict, but a write with version > v had **started but not yet been acked** when the read began. These are reads that landed in an inconsistency window.

Both are broken down by follower vs leader (LF) and by non-coordinator vs coordinator (Leaderless). Coordinator here means the node that coordinated the latest write to that key started before the read.
