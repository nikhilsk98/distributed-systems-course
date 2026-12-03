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


**Run parameters.** 32 workers. 5 s warmup and then 45 s measured per run. 16 runs: LF (5,1), (1,5), (3,3) and Leaderless (5,1), each at 1%, 10%, 50%, and 90% writes. 1,000 keys, Zipf s = 1.1, K = 20, p = 0.7, seed 1. Integration tests ran against the AWS cluster from the load-tester instance (`results/aws/tests.txt`) and against the local docker-compose clusters (`results/local/tests.txt`). All of them passed in both places.

## 4. Results

**Tests.** Every unit and integration test passes, locally and on AWS. The section D tests exist twice. `internal/api/cluster_test.go` runs them in-process on five real nodes over HTTP with the spec delays (`go test ./...`, no docker). `tests/integration` runs them against the live docker and EC2 clusters. On AWS the measured single-write latencies were **1 ms (W=1), 404 ms (W=3), and 1007 ms (W=5)**, against the expected 0/400/1000 ms. The local_read window test saw 102 stale or missing follower observations *before* the ack with W=5, and 107 *after* the ack with W=1. With W=1 the followers converged 1.18 s after the write, inside the 1.5 s bound. In the leaderless test, a random coordinator got 100 inconsistent reads from the other nodes during the roughly 1 s write. After the ack, both the coordinator and the other nodes returned the new value.

Figures 1-4 show one write ratio each. Rows: read latency (histogram and CDF), write latency (histogram and CDF), and the read/write interval distributions. All x-axes are log-scale, and the CDF markers are p50 (●), p95 (■), and p99 (▲). The percentiles quoted below are from the throughput table that follows Figure 4.

<div class="fig" markdown="1">

![Figure 1](figures/dist_wr01.png)

<p class="cap">Figure 1. 1% writes: read and write latency (histogram, CDF) and same-key read/write intervals.</p>

**Observations.** Reads form two clusters: the R=1 configs (LF W=5 R=1 and Leaderless) read locally at 0.3 ms p50, while the R>1 configs sit at 51.5-51.7 ms, the 50 ms `/internal/read` sleep plus about one in-VPC round trip, because the peer reads run in parallel. R=5 has the wider read tail (p99 64.5 ms vs 52.5 ms for R=3) because it waits for the slowest of 4 peers instead of 2. Writes are three near-vertical lines at 0.6 ms (W=1), 403.5 ms (W=3) and 1006.3 ms (W=5 and Leaderless): the fixed sleeps in the sequential replication loop set the latency, so p50 to p95 spreads only 1-6 ms. The one notable outlier is the LF W=5 R=1 read max of 225 ms (p99 2.9 ms): it was served by the leader, it was the only slow read in its time window (the other four nodes answered in under 1 ms), and the next-slowest read in the run took 62 ms. It is an isolated event, and since the logs hold no CPU or GC data, its cause is unknown. In the interval row, the median read→preceding-write gap is 240-280 ms for the R=1 configs and about 1.15 s for the R>1 configs. That follows the write rate: the R=1 configs run about 2,950 ops/s (λ_w ≈ 31/s, K/λ_w ≈ 0.65 s) and the R>1 configs about 600 ops/s (λ_w ≈ 6/s, K/λ_w ≈ 3.2 s), so the recency buffer spans more time. Write→next-read gaps are short (medians 4-18 ms) because reads are 99% of traffic and 70% of them pick one of the 20 most recently written keys, which is the generator working as designed.

</div>

<div class="fig" markdown="1">

![Figure 2](figures/dist_wr10.png)

<p class="cap">Figure 2. 10% writes: same panels as Figure 1.</p>

**Observations.** The latency structure is the same as in Figure 1, and the R=1 read tails are smaller (p99 2.1 and 1.6 ms, max 14.6 and 12.2 ms). For the R>1 configs the median read→preceding-write gap shrinks to 126 ms (W=1 R=5) and 238 ms (W=3 R=3) because λ_w rises to 70/s and 37/s and the buffer turns over faster. For the R=1 configs λ_w stays at about 32/s (32 workers, each blocked about 1 s per write), yet the median drops to about 24 ms, so here timing matters more than rate. 24% of LF W=5 R=1 reads and 21% of Leaderless reads sit in a spike at 0.9-1.1 s, roughly the W=5 write latency. The obvious explanation, that a worker re-reads the key it just wrote, does not fit the log: the buffer is shared by all 32 workers, and the median spike read *starts* 29-34 ms before the preceding write is acked, which the worker that sent the write could not do. What the log does show is that W=5 writes move in cohorts: 86% of 50 ms intervals contain no write start, against 20% for random arrivals. The likely explanation is that workers whose writes finish together read together, picking keys from the cohort sent about 1 s earlier that is just finishing, so those reads land at the very end of a write's window. W=3 R=3 shows no matching spike near 400 ms (5% of reads), and its writes are not bunched; a likely reason is that its workers spend only about half their time in writes, against 99.7% for W=5.

</div>

<div class="fig" markdown="1">

![Figure 3](figures/dist_wr50.png)

<p class="cap">Figure 3. 50% writes: same panels as Figure 1.</p>

**Observations.** Read latencies keep the same two clusters. The R=1 read tail grows a little for LF W=5 R=1 (p99 4.5 ms, max 19.2 ms against 2.1 and 14.6 ms at 10%) but not for Leaderless (p99 1.7 ms, max 15.8 ms). Each of those runs has only about 1,450 reads, and I have no data that points to a cause, so I only report it. W=3 R=3 reads pick up a slightly longer tail (p99 57.1 ms). Writes are still sharp lines at 403.6 and about 1007 ms, and W=1 stays at 0.5 ms p50. The median read→preceding-write gap is 2.3 ms (LF W=5 R=1) and 2.7 ms (Leaderless), with the same ≈1 s cohort spike now holding 22-27% of reads; the writes are even more bunched (94% of 50 ms intervals have no write start). W=1 R=5 is at 13.6 ms and W=3 R=3 at 125 ms, and 84-94% of all reads fall inside the 0-1.2 s replication window (last column of the stale table).

</div>

<div class="fig" markdown="1">

![Figure 4](figures/dist_wr90.png)

<p class="cap">Figure 4. 90% writes: same panels as Figure 1.</p>

**Observations.** The key panel is the W=1 R=5 write CDF, which smears from 0.3 ms to about 700 ms (p50 3.2 ms, p95 77.6 ms, p99 660 ms). 96% of writes finish within 100 ms and 4% form a separate cluster near 650-700 ms. This fits the admission-control backpressure: about 800 writes/s, each holding a slot for its roughly 1 s background replication loop, keeps about 800 loops in flight, which is the cap, so new writes queue for a slot. The logs do not record slot waits, so this is inferred from the rate and the cap. This is the long tail the spec asks about, and it shows the hidden cost of W=1: replication leaves the client's critical path but still loads the leader. The other write configs stay sharp lines (403.6 ms and 1007-1009 ms). Write→next-read gaps are long (medians 103 ms for W=1 R=5, about 1.0-1.2 s for Leaderless and W=3 R=3, 2.0 s for LF W=5 R=1, with 26-54% beyond 1.2 s) because reads are only 10% of traffic, so the next read of a key comes later. The slow configs completed only 196-435 reads in 45 s, so their read percentiles and stale percentages carry wide uncertainty.

</div>

### Throughput and latency percentiles

<div class="keep" markdown="1">

Latencies in ms, AWS, 45 s per run. **Throughput** is completed operations divided by the 45 s measured window (the 5 s warmup excluded); the model-check table in §5 uses the same values. No run had any read or write errors.

| W% | Config | ops/s | R p50 | R p95 | R p99 | R max | W p50 | W p95 | W p99 | W max | R err | W err |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | LF W=1 R=5 | 619 | 51.7 | 54.5 | 64.5 | 93.4 | 0.6 | 1.5 | 7.3 | 19.1 | 0 | 0 |
| 1 | LF W=3 R=3 | 580 | 51.5 | 52.1 | 52.5 | 58.0 | 403.5 | 404.6 | 404.9 | 405.3 | 0 | 0 |
| 1 | LF W=5 R=1 | 2965 | 0.3 | 0.5 | 2.9 | 225.3 | 1006.3 | 1012.2 | 1024.0 | 1076.4 | 0 | 0 |
| 1 | Leaderless W=5 R=1 | 2924 | 0.3 | 0.6 | 2.3 | 51.9 | 1006.3 | 1009.7 | 1026.5 | 1061.6 | 0 | 0 |
| 10 | LF W=1 R=5 | 683 | 51.6 | 54.0 | 61.7 | 106.0 | 0.5 | 1.3 | 5.8 | 25.2 | 0 | 0 |
| 10 | LF W=3 R=3 | 368 | 51.6 | 52.1 | 52.4 | 62.1 | 403.3 | 404.3 | 404.7 | 407.7 | 0 | 0 |
| 10 | LF W=5 R=1 | 314 | 0.3 | 0.6 | 2.1 | 14.6 | 1007.3 | 1011.8 | 1037.1 | 1049.3 | 0 | 0 |
| 10 | Leaderless W=5 R=1 | 318 | 0.3 | 0.6 | 1.6 | 12.2 | 1006.6 | 1010.1 | 1016.4 | 1042.9 | 0 | 0 |
| 50 | LF W=1 R=5 | 1220 | 51.5 | 53.0 | 56.7 | 80.3 | 0.5 | 0.9 | 4.1 | 28.5 | 0 | 0 |
| 50 | LF W=3 R=3 | 142 | 51.8 | 52.4 | 57.1 | 85.8 | 403.6 | 404.8 | 408.2 | 421.6 | 0 | 0 |
| 50 | LF W=5 R=1 | 65 | 0.4 | 1.5 | 4.5 | 19.2 | 1007.7 | 1012.5 | 1054.8 | 1060.9 | 0 | 0 |
| 50 | Leaderless W=5 R=1 | 64 | 0.4 | 0.9 | 1.7 | 15.8 | 1006.5 | 1009.2 | 1016.0 | 1047.4 | 0 | 0 |
| 90 | LF W=1 R=5 | 888 | 51.8 | 54.9 | 63.2 | 90.0 | 3.2 | 77.6 | 660.4 | 696.8 | 0 | 0 |
| 90 | LF W=3 R=3 | 88 | 51.9 | 54.8 | 68.3 | 84.2 | 403.6 | 405.4 | 419.3 | 466.0 | 0 | 0 |
| 90 | LF W=5 R=1 | 36 | 0.5 | 1.5 | 6.4 | 8.1 | 1009.3 | 1014.8 | 1022.4 | 1042.3 | 0 | 0 |
| 90 | Leaderless W=5 R=1 | 37 | 0.4 | 1.3 | 3.8 | 8.5 | 1006.7 | 1010.7 | 1041.9 | 1043.5 | 0 | 0 |

</div>

<div class="fig" markdown="1">

![Figure 5](figures/stale_reads.png)

<p class="cap">Figure 5. Window-stale reads as % of reads (left) and strict-stale read counts (right), per config and write ratio.</p>

**Observations.** The R=1 configs stay near 50% window-stale (46-58%) at every ratio. Their write rate is about 31-32/s at every ratio, so the recency buffer always spans about 0.65 s; 75-87% of their reads come within 1.2 s of a write to the same key, and the follower or non-coordinator copy is still being updated for much of that window. W=3 R=3 rises from 2.7% to 20.7% as the write share grows, because more keys have a write in flight; a 3-node read includes the leader with probability 0.6, and then the newest version wins. W=1 R=5 is near 0 (0.01-0.24%) until 90% writes (11.8%). Every R=5 read includes the leader, so a window-stale read there means the leader had not yet applied the write; with all admission slots full, writes wait for a slot before they get a version, so these are most likely reads of writes still in that queue. The right panel is empty on purpose: there were 0 strict-stale reads across all 422,154 reads.

</div>

<div class="keep" markdown="1">

**Stale reads** (strict = acked-write violation; window = read landed in an in-flight write's window).

<p class="legend">Config labels: LF a/b = Leader-Follower with W=a, R=b; LL 5/1 = Leaderless, W=5, R=1. "On follower/non-coord" means follower for LF and non-coordinator for LL.</p>

| W% | Config | Reads | Strict | Window | Window % | On follower/non-coord | On leader/coord | Reads ≤1.2 s after write % |
|---|---|---|---|---|---|---|---|---|
| 1 | LF 1/5 | 27550 | 0 | 2 | 0.01 | 0 | 2 | 44.0 |
| 1 | LF 3/3 | 25816 | 0 | 697 | 2.70 | 696 | 1 | 42.9 |
| 1 | LF 5/1 | 132035 | 0 | 64773 | 49.06 | 64769 | 4 | 83.3 |
| 1 | LL 5/1 | 130199 | 0 | 61504 | 47.24 | 58725 | 2779 | 83.3 |
| 10 | LF 1/5 | 27610 | 0 | 35 | 0.13 | 0 | 35 | 87.0 |
| 10 | LF 3/3 | 14880 | 0 | 1650 | 11.09 | 1646 | 4 | 83.9 |
| 10 | LF 5/1 | 12691 | 0 | 6744 | 53.14 | 6737 | 7 | 84.7 |
| 10 | LL 5/1 | 12888 | 0 | 6770 | 52.53 | 6459 | 311 | 84.2 |
| 50 | LF 1/5 | 27555 | 0 | 66 | 0.24 | 0 | 66 | 94.0 |
| 50 | LF 3/3 | 3220 | 0 | 511 | 15.87 | 511 | 0 | 86.2 |
| 50 | LF 5/1 | 1463 | 0 | 763 | 52.15 | 748 | 15 | 83.5 |
| 50 | LL 5/1 | 1426 | 0 | 719 | 50.42 | 691 | 28 | 85.3 |
| 90 | LF 1/5 | 3976 | 0 | 469 | 11.80 | 160 | 309 | 94.5 |
| 90 | LF 3/3 | 435 | 0 | 90 | 20.69 | 89 | 1 | 84.1 |
| 90 | LF 5/1 | 196 | 0 | 91 | 46.43 | 87 | 4 | 75.5 |
| 90 | LL 5/1 | 214 | 0 | 125 | 58.41 | 117 | 8 | 86.9 |

</div>

## 5. Analysis

**Where the latencies come from.** Write latency is set entirely by the *sequential* replication loop. Each extra required ack costs one 100 ms replica sleep plus one 200 ms coordinator sleep. That is why the write CDFs are vertical lines at 403 ms (W=3) and 1006 ms (W=5), only 3-6 ms above the model: those few ms are the in-VPC RTTs and JSON handling. With W=1 the client gets its ack after the local write alone (p50 = 0.5 ms). Read latency splits into two clusters. R=1 reads are local, at 0.3 ms p50, which is essentially one in-VPC round trip. R>1 reads cost **max over R-1 parallel peers** of (RTT + 50 ms), so they sit at 51.5-51.9 ms p50 for both R=3 and R=5. Because the peer reads run in parallel, R=5 costs no more than R=3 at the median. What R does change is the tail: the read waits for the *slowest* of R-1 calls, so the more peers, the more chances to hit a slow one. That shows up in the p99 values at 1-10% writes (W=1 R=5 at 64.5/61.7 ms against W=3 R=3 at 52.5/52.4 ms).

**Best Leader-Follower configuration per ratio, and the model check.** With 32 closed-loop workers, throughput ≈ 32 / E[latency], where E[latency] = (1-w)·E[read] + w·E[write]. Plugging in the ideal per-op costs (read 0.3 or 51.6 ms; write 0.5, 403.5, or 1006 ms) predicts both the per-op mean and the measured throughput within about 6% in 15 of 16 runs:

| W% | Config | ideal E[lat] ms | measured E[lat] ms | predicted ops/s (32/E) | measured ops/s |
|---|---|---|---|---|---|
| 1 | LF W=5 R=1 | 10.4 | 10.5 | 3054 | 2965 |
| 1 | LF W=1 R=5 | 51.1 | 51.7 | 619 | 619 |
| 1 | LF W=3 R=3 | 55.1 | 55.0 | 582 | 580 |
| 1 | Leaderless | 10.4 | 10.5 | 3057 | 2924 |
| 1 | **best LF: LF W=5 R=1** | | | | |
| 10 | LF W=5 R=1 | 100.9 | 101.2 | 316 | 314 |
| 10 | LF W=1 R=5 | 46.5 | 46.9 | 682 | 683 |
| 10 | LF W=3 R=3 | 86.8 | 86.8 | 369 | 368 |
| 10 | Leaderless | 100.9 | 101.0 | 317 | 318 |
| 10 | **best LF: LF W=1 R=5** | | | | |
| 50 | LF W=5 R=1 | 503.1 | 504.8 | 63 | 65 |
| 50 | LF W=1 R=5 | 26.1 | 26.1 | 1224 | 1220 |
| 50 | LF W=3 R=3 | 227.6 | 227.8 | 140 | 142 |
| 50 | Leaderless | 503.1 | 503.6 | 64 | 64 |
| 50 | **best LF: LF W=1 R=5** | | | | |
| 90 | LF W=5 R=1 | 905.4 | 908.9 | 35 | 36 |
| 90 | LF W=1 R=5 | 5.6 | 36.3 | 882 | 888 |
| 90 | LF W=3 R=3 | 368.3 | 368.9 | 87 | 88 |
| 90 | Leaderless | 905.4 | 907.0 | 35 | 37 |
| 90 | **best LF: LF W=1 R=5** | | | | |

Setting the two lines equal: E[W=5 R=1] = 0.3(1-w) + 1006w = 0.3 + 1005.7w and E[W=1 R=5] = 51.6(1-w) + 0.5w = 51.6 - 51.1w, so 0.3 + 1005.7w = 51.6 - 51.1w gives w = 51.3 / 1056.8 ≈ **4.85% writes**. Below that, (5,1) wins because cheap local reads dominate. Above it, (1,5) wins because it never makes a client wait on replication. **W=3 R=3 is never the latency winner**: it pays the quorum-read cost *and* 400 ms per write. Its value is durability and availability (see below), not speed. So the best config is **(5,1) at 1% writes, and (1,5) at 10%, 50%, and 90% writes**. The one run where the model misses is W=1 R=5 at 90%: predicted 5.6 ms, measured 36.3 ms. There, writes are cheap for the client but *not* for the leader. Every acked write leaves a 1 s background loop of 4 RPCs. At about 800 writes/s the leader is running about 800 of those loops at once, which is a queue at the leader. On the first attempt it had no bound. The 1 GiB t3.micro leader stalled completely (the kernel log showed `nf_conntrack: table full, dropping packet`) and had to be restarted. That aborted run had 239 errors and writes up to 5 s (`results/aws/overload_lf_w1r5_wr90_no_admission_control.json`). With the 800-slot admission control, the overload turns into backpressure instead: the write p99 rises to 660 ms (clients wait for a replication slot), with zero errors. This is the hidden cost of "fast" W=1. Client latency does not show the replication work, but the leader still has to do it, and at high write rates the leader is the bottleneck.

**Durability and availability (CAP).** *W=1* acks before any replica exists. If the leader crashes in the next ~1 s, acked writes are lost, which is a durability failure that W+R>N cannot fix because the overlap guarantee assumes the W copies exist. *W=5* survives any 4 failures for data already written, but a single dead follower makes **every write fail with 503**: you get maximum durability and minimum write availability. *R=5* makes every read fail if any one node is down, and *R=1* keeps reads available on any live node. *(3,3)* tolerates 2 node failures for both reads and writes while keeping W+R>N, and that balance is why majority quorums are the default in real systems. In CAP terms, during a partition the minority side of a (3,3) cluster refuses requests, so it stays consistent and unavailable (CP). (5,1) gives up write availability. (1,5) gives up read availability *and* durability. No configuration elects a new leader, so a leader failure stops all LF writes. Leaderless has no single point of failure for routing, but with W=5 it is just as write-unavailable as LF (5,1) when any node is down.

**Leaderless vs Leader-Follower.** With identical W/R (5,1), the two behave the same on every metric: throughput (2924 vs 2965 ops/s at 1%), read p50 (0.3 ms), write p50 (1006 ms), and window-stale share (47-58% vs 46-53%). That is expected, because the per-write work is identical. The differences are structural. Leaderless spreads write *coordination* over all 5 nodes, so no single node does all the replication work, which is the exact failure mode that took down the LF leader in the W=1 run. It also has no leader to lose. The costs: (1) versions come from five independent counters, so two coordinators writing the same key concurrently can pick the same counter. The node-id tie-break picks one deterministically, and the other update is **silently lost** (LWW). The final health check showed all 5 nodes converged on the same 367 keys, but convergence is not the same as preserving both writes. (2) The coordinator answers its own reads freshly, but the other 4 nodes don't until the loop reaches them. Most leaderless window-stale reads (94-96%) were on non-coordinators. The few on "coordinators" happened because, on hot keys, a *different* node's newer write was in flight.

**Where window-stale reads came from, and why strict-stale was zero.** Window-stale reads were common exactly where R=1 meets a 1 s write: about 50% of all reads in LF (5,1) and Leaderless. **99.96% of the LF (5,1) ones were on followers, and 94-96% of the Leaderless ones on non-coordinators.** The leader writes locally *before* replicating, so leader reads are fresh. Why so many? The generator works as designed. In those configs 75-87% of reads followed a write to the same key within 1.2 s (last column of the stale table). Across Figures 1-4 the median read→preceding-write gap ranges from about 1 ms to about 1.2 s. It is longest at 1% writes for the R>1 configs, where only about 6 writes/s arrive and the buffer spans about 3 s, and shortest at 50-90% writes, where λ_w is high (up to 800/s) or the writes come in cohorts that put reads right next to write sends. With Zipf skew, the top keys almost always have a write in flight. In (3,3), the window-stale rate (2.7-21%) is lower because a 3-node read includes the leader with probability 1/5 + 4/5·2/4 = 0.6, and once the leader is in the read set, the highest version wins. In (1,5) every read includes the leader, so window-stale reads are almost zero. The ones that do show up (0.01-0.24%, rising to 11.8% at 90%) are reads that started after the client *sent* a write that the leader had not applied yet (it was still on the wire, or waiting for an admission slot at 90%). **strict_stale = 0 in all 16 runs (≈ 422,000 reads).** This is the correctness check. In every config, W + R > N, and for LF the leader is the version authority, so once a write is acked, any read that starts afterwards must see a version at least that new. For (5,1) the read's own node holds the acked value. For (1,5) and (3,3) the read set intersects the W acked nodes. For Leaderless (5,1) all 5 nodes hold the value at ack time. The integration tests show the other side of this: `local_read` skips the quorum, and it *does* see the window. So the system is consistent for every acked write, and stale only for reads that are concurrent with an unacknowledged write. That is linearizable-looking behaviour for completed operations, without any guarantee for concurrent ones.

**Long tails.** The sleep-dominated paths have almost no tail: W=3 and W=5 writes and R>1 reads stay within about 8 ms of their medians at p95, because a fixed sleep dominates every request. The R=5 read tail (p99 up to 64.5 ms against 52.5 ms for R=3) comes from waiting for the slowest of 4 parallel peers instead of 2. The 225 ms LF (5,1) read max at 1% is a single isolated event on the leader, with no matching slowdown on other nodes, and its cause is unknown. The one systematic tail is the W=1 R=5 write at 90% (p99 660 ms), which comes from queueing for an admission slot. The pre-fix runs were much worse: with the connection-reuse/conntrack bug described below, write p99 reached 2.6-4.0 s and up to 539 writes per run failed with 503 (`results/aws/attempt1_before_keepalive_fix.log`, `results/aws/overload_lf_w1r5_wr90_no_admission_control.json`).

**Two engineering problems the measurements exposed.** (1) The first AWS attempt had 503s and 2-4 s writes because `send()` closed response bodies unread. Go then never reuses the connection, so every replication opened a new TCP connection. Combined with the 7,680-entry conntrack table on t3.micro, new SYNs were dropped (18,920 SYN retransmits on the leader). Draining the bodies, and raising `nf_conntrack_max` in the deploy script, fixed it with zero errors. Everything above comes from the re-run. (2) The W=1 overload described above, fixed with admission control. Neither problem showed up locally, which is a good argument for measuring on the real target.


## 6. Which database fits which application

- **LF W=5, R=1 (synchronous replication, local reads).** Read-mostly data where every acknowledged write must survive a node loss and any replica may serve reads: product catalogs, user profiles, feature flags, configuration stores, DNS-like lookups. Writes are rare and can afford ~1 s; reads are sub-millisecond from any node and stay correct even with 4 of 5 nodes down.
- **LF W=1, R=5 (fast writes, quorum reads).** Write-heavy ingestion where a write must not block and losing the last few on a leader crash is tolerable: click/telemetry streams, metrics counters, activity logs, IoT readings. A cheaper real-world variant is W=1 with reads routed to the leader. R=5 is the price of making follower reads correct without waiting on writes, and it is fragile because one dead node blocks reads.
- **LF W=3, R=3 (majority quorums).** Balanced workloads that need both durability (a write survives 2 failures) and availability (a majority answers reads and writes): shopping carts, order status, session state, account settings. This is the classic Raft/Paxos-style majority point and the one I would pick when unsure.
- **Leaderless W=5, R=1.** Any-node writes with no single leader to fail over: geo-distributed or always-writable stores where clients write to the nearest node (Dynamo/Cassandra-style) and brief staleness is fine, such as social feeds, "likes", presence, shopping-cart merges with LWW, and caches of derived data. It is a poor fit for anything that needs read-your-writes across nodes during the write, or for concurrent updates to the same key (LWW drops one), so not for bank balances or inventory counters.

## 7. TurboQuant and scalability (condensed; full version in `docs/turboquant_scalability.pdf`)

TurboQuant (Zandieh, Daliri, Hadian, Mirrokni; arXiv:2504.19874; Google Research blog, March 2026) compresses LLM KV-cache vectors online. It applies a random rotation so that every coordinate follows a known concentrated (Beta-like) distribution, then uses a precomputed optimal scalar quantizer, and adds a 1-bit QJL sketch of the residual so that inner products stay unbiased. The paper reports quality neutrality at 3.5 bits per channel and marginal loss at 2.5 bits, KV compression above 5x (the blog headlines about 6x), and MSE distortion within about 2.7x of the information-theoretic lower bound 4^-b. The blog also reports up to 8x faster attention logits at 4-bit versus 32-bit keys on H100. In nearest-neighbour search it beats product quantization on recall, with indexing time near zero. The course concepts it connects to:

- **Bottleneck.** At long context, KV memory, not compute, caps concurrent sequences per GPU, so compressing it is a software way to scale up instead of scaling out.
- **Data movement.** Decode is memory-bandwidth bound, so fewer bytes per token means faster attention, the same reasoning as shrinking payloads and network hops.
- **Hotspots.** The rotation spreads outlier channels the way hashing spreads Zipfian keys across shards. My load generator creates exactly that kind of skew on purpose.
- **Metadata overhead.** Older block quantizers spend 1-2 extra bits per value on per-block constants, much like headers and version stamps. Our (counter, node) per-key versions are small next to their values, but four sequential replication RPCs per write are a large coordination cost.
- **Statelessness and online operation.** There is no calibration and no global state; each vector is independent, so the work is embarrassingly parallel and indexing is nearly free. PQ's k-means is the expensive "rebalance before serving" step.
- **Caching.** The KV cache is a memory-for-compute cache, and compression raises its effective capacity.
- **Accuracy vs cost.** TurboQuant takes bounded, provable error for big gains, just as we chose W/R to trade staleness and durability for latency. The two-stage design is a fast path plus a correction.
- **Moving state.** Smaller KV state is cheaper to replicate or ship between GPUs and nodes (disaggregated prefill/decode). This HW showed that replication cost scales with replicas × round trips.
- **Limits.** A proven lower bound tells you when to stop optimizing, the way W+R>N and CAP tell us what no design can beat.

## 8. Conclusion

The measured latencies match the sleep model within a few ms: writes at 0.5, 403.5 and 1006 ms against the expected 0/400/1000 ms, and quorum reads at about 51.5 ms against 50 ms plus one round trip. On latency, LF (5,1) is the best configuration below about 4.9% writes and LF (1,5) above it; (3,3) never wins on latency, but it is the only configuration that tolerates 2 node failures for both reads and writes. strict_stale = 0 in all 16 runs (422,154 reads) confirms that W + R > N gives every read the latest acked write, while the window-stale counts show how often reads land in the in-flight window of an unacknowledged write. Leaderless behaves like LF (5,1) on every metric but removes the single coordinator, at the cost of losing one of two concurrent writes to the same key under last-writer-wins. Finally, two real-hardware bugs (connection reuse exhausting the conntrack table, and unbounded background replication overloading the W=1 leader) appeared only on AWS, never in local runs.

## 9. AI assistance disclosure

<!-- TODO(Nikhil): adjust this wording so it says exactly what I did myself and what the AI did before submitting. -->

I used AI assistance throughout this assignment. An AI assistant proposed the overall design (versioning scheme, early-ack with background replication, staleness definitions, key generator, AWS deployment approach). An AI coding assistant implemented the Go service, the unit and integration tests, the load generator, the Terraform and shell scripts, the Python analysis and plotting, and drafted the report, the TurboQuant write-up and the handover notes. I reviewed the design and code, ran and checked the results, compared measured latencies against the expected 0/400/1000 ms, and edited the text. I have studied all of the code and can explain how it works.
