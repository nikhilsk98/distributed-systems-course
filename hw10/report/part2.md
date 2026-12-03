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

{{PERF}}

</div>

<div class="fig" markdown="1">

![Figure 5](figures/stale_reads.png)

<p class="cap">Figure 5. Window-stale reads as % of reads (left) and strict-stale read counts (right), per config and write ratio.</p>

**Observations.** The R=1 configs stay near 50% window-stale (46-58%) at every ratio. Their write rate is about 31-32/s at every ratio, so the recency buffer always spans about 0.65 s; 75-87% of their reads come within 1.2 s of a write to the same key, and the follower or non-coordinator copy is still being updated for much of that window. W=3 R=3 rises from 2.7% to 20.7% as the write share grows, because more keys have a write in flight; a 3-node read includes the leader with probability 0.6, and then the newest version wins. W=1 R=5 is near 0 (0.01-0.24%) until 90% writes (11.8%). Every R=5 read includes the leader, so a window-stale read there means the leader had not yet applied the write; with all admission slots full, writes wait for a slot before they get a version, so these are most likely reads of writes still in that queue. The right panel is empty on purpose: there were 0 strict-stale reads across all 422,154 reads.

</div>

<div class="keep" markdown="1">

**Stale reads** (strict = acked-write violation; window = read landed in an in-flight write's window).

<p class="legend">Config labels: LF a/b = Leader-Follower with W=a, R=b; LL 5/1 = Leaderless, W=5, R=1. "On follower/non-coord" means follower for LF and non-coordinator for LL.</p>

{{STALE}}

</div>

## 5. Analysis

**Where the latencies come from.** Write latency is set entirely by the *sequential* replication loop. Each extra required ack costs one 100 ms replica sleep plus one 200 ms coordinator sleep. That is why the write CDFs are vertical lines at 403 ms (W=3) and 1006 ms (W=5), only 3-6 ms above the model: those few ms are the in-VPC RTTs and JSON handling. With W=1 the client gets its ack after the local write alone (p50 = 0.5 ms). Read latency splits into two clusters. R=1 reads are local, at 0.3 ms p50, which is essentially one in-VPC round trip. R>1 reads cost **max over R-1 parallel peers** of (RTT + 50 ms), so they sit at 51.5-51.9 ms p50 for both R=3 and R=5. Because the peer reads run in parallel, R=5 costs no more than R=3 at the median. What R does change is the tail: the read waits for the *slowest* of R-1 calls, so the more peers, the more chances to hit a slow one. That shows up in the p99 values at 1-10% writes (W=1 R=5 at 64.5/61.7 ms against W=3 R=3 at 52.5/52.4 ms).

**Best Leader-Follower configuration per ratio, and the model check.** With 32 closed-loop workers, throughput ≈ 32 / E[latency], where E[latency] = (1-w)·E[read] + w·E[write]. Plugging in the ideal per-op costs (read 0.3 or 51.6 ms; write 0.5, 403.5, or 1006 ms) predicts both the per-op mean and the measured throughput within about 6% in 15 of 16 runs:

{{MODEL}}

Setting the two lines equal: E[W=5 R=1] = 0.3(1-w) + 1006w = 0.3 + 1005.7w and E[W=1 R=5] = 51.6(1-w) + 0.5w = 51.6 - 51.1w, so 0.3 + 1005.7w = 51.6 - 51.1w gives w = 51.3 / 1056.8 ≈ **4.85% writes**. Below that, (5,1) wins because cheap local reads dominate. Above it, (1,5) wins because it never makes a client wait on replication. **W=3 R=3 is never the latency winner**: it pays the quorum-read cost *and* 400 ms per write. Its value is durability and availability (see below), not speed. So the best config is **(5,1) at 1% writes, and (1,5) at 10%, 50%, and 90% writes**. The one run where the model misses is W=1 R=5 at 90%: predicted 5.6 ms, measured 36.3 ms. There, writes are cheap for the client but *not* for the leader. Every acked write leaves a 1 s background loop of 4 RPCs. At about 800 writes/s the leader is running about 800 of those loops at once, which is a queue at the leader. On the first attempt it had no bound. The 1 GiB t3.micro leader stalled completely (the kernel log showed `nf_conntrack: table full, dropping packet`) and had to be restarted. That aborted run had 239 errors and writes up to 5 s (`results/aws/overload_lf_w1r5_wr90_no_admission_control.json`). With the 800-slot admission control, the overload turns into backpressure instead: the write p99 rises to 660 ms (clients wait for a replication slot), with zero errors. This is the hidden cost of "fast" W=1. Client latency does not show the replication work, but the leader still has to do it, and at high write rates the leader is the bottleneck.

**Durability and availability (CAP).** *W=1* acks before any replica exists. If the leader crashes in the next ~1 s, acked writes are lost, which is a durability failure that W+R>N cannot fix because the overlap guarantee assumes the W copies exist. *W=5* survives any 4 failures for data already written, but a single dead follower makes **every write fail with 503**: you get maximum durability and minimum write availability. *R=5* makes every read fail if any one node is down, and *R=1* keeps reads available on any live node. *(3,3)* tolerates 2 node failures for both reads and writes while keeping W+R>N, and that balance is why majority quorums are the default in real systems. In CAP terms, during a partition the minority side of a (3,3) cluster refuses requests, so it stays consistent and unavailable (CP). (5,1) gives up write availability. (1,5) gives up read availability *and* durability. No configuration elects a new leader, so a leader failure stops all LF writes. Leaderless has no single point of failure for routing, but with W=5 it is just as write-unavailable as LF (5,1) when any node is down.

**Leaderless vs Leader-Follower.** With identical W/R (5,1), the two behave the same on every metric: throughput (2924 vs 2965 ops/s at 1%), read p50 (0.3 ms), write p50 (1006 ms), and window-stale share (47-58% vs 46-53%). That is expected, because the per-write work is identical. The differences are structural. Leaderless spreads write *coordination* over all 5 nodes, so no single node does all the replication work, which is the exact failure mode that took down the LF leader in the W=1 run. It also has no leader to lose. The costs: (1) versions come from five independent counters, so two coordinators writing the same key concurrently can pick the same counter. The node-id tie-break picks one deterministically, and the other update is **silently lost** (LWW). The final health check showed all 5 nodes converged on the same 367 keys, but convergence is not the same as preserving both writes. (2) The coordinator answers its own reads freshly, but the other 4 nodes don't until the loop reaches them. Most leaderless window-stale reads (94-96%) were on non-coordinators. The few on "coordinators" happened because, on hot keys, a *different* node's newer write was in flight.

**Where window-stale reads came from, and why strict-stale was zero.** Window-stale reads were common exactly where R=1 meets a 1 s write: about 50% of all reads in LF (5,1) and Leaderless. **99.96% of the LF (5,1) ones were on followers, and 94-96% of the Leaderless ones on non-coordinators.** The leader writes locally *before* replicating, so leader reads are fresh. Why so many? The generator works as designed. In those configs 75-87% of reads followed a write to the same key within 1.2 s (last column of the stale table). Across Figures 1-4 the median read→preceding-write gap ranges from about 1 ms to about 1.2 s. It is longest at 1% writes for the R>1 configs, where only about 6 writes/s arrive and the buffer spans about 3 s, and shortest at 50-90% writes, where λ_w is high (up to 800/s) or the writes come in cohorts that put reads right next to write sends. With Zipf skew, the top keys almost always have a write in flight. In (3,3), the window-stale rate (2.7-21%) is lower because a 3-node read includes the leader with probability 1/5 + 4/5·2/4 = 0.6, and once the leader is in the read set, the highest version wins. In (1,5) every read includes the leader, so window-stale reads are almost zero. The ones that do show up (0.01-0.24%, rising to 11.8% at 90%) are reads that started after the client *sent* a write that the leader had not applied yet (it was still on the wire, or waiting for an admission slot at 90%). **strict_stale = 0 in all 16 runs (≈ 422,000 reads).** This is the correctness check. In every config, W + R > N, and for LF the leader is the version authority, so once a write is acked, any read that starts afterwards must see a version at least that new. For (5,1) the read's own node holds the acked value. For (1,5) and (3,3) the read set intersects the W acked nodes. For Leaderless (5,1) all 5 nodes hold the value at ack time. The integration tests show the other side of this: `local_read` skips the quorum, and it *does* see the window. So the system is consistent for every acked write, and stale only for reads that are concurrent with an unacknowledged write. That is linearizable-looking behaviour for completed operations, without any guarantee for concurrent ones.

**Long tails.** The sleep-dominated paths have almost no tail: W=3 and W=5 writes and R>1 reads stay within about 8 ms of their medians at p95, because a fixed sleep dominates every request. The R=5 read tail (p99 up to 64.5 ms against 52.5 ms for R=3) comes from waiting for the slowest of 4 parallel peers instead of 2. The 225 ms LF (5,1) read max at 1% is a single isolated event on the leader, with no matching slowdown on other nodes, and its cause is unknown. The one systematic tail is the W=1 R=5 write at 90% (p99 660 ms), which comes from queueing for an admission slot. The pre-fix runs were much worse: with the connection-reuse/conntrack bug described below, write p99 reached 2.6-4.0 s and up to 539 writes per run failed with 503 (`results/aws/attempt1_before_keepalive_fix.log`, `results/aws/overload_lf_w1r5_wr90_no_admission_control.json`).

**Two engineering problems the measurements exposed.** (1) The first AWS attempt had 503s and 2-4 s writes because `send()` closed response bodies unread. Go then never reuses the connection, so every replication opened a new TCP connection. Combined with the 7,680-entry conntrack table on t3.micro, new SYNs were dropped (18,920 SYN retransmits on the leader). Draining the bodies, and raising `nf_conntrack_max` in the deploy script, fixed it with zero errors. Everything above comes from the re-run. (2) The W=1 overload described above, fixed with admission control. Neither problem showed up locally, which is a good argument for measuring on the real target.
