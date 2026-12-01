# HW10 handover notes (read this before the mock interview)

You're picking up my replicated KV store. One Go binary, `kvnode`, plays three roles depending on `ROLE`. The code is short. Most of the "interesting" behaviour lives in two functions: `cluster.Client.Replicate` and `cluster.Client.ReadQuorum`.

## 1. How a request flows

### Leader-Follower, `POST /set` to the leader (`api.handleSet`)
1. Validate: empty key gives 400, a missing `value` gives 400, and `""` is fine (`ValidateSet`, which uses `*string` to tell the cases apart).
2. `store.WriteNew(key, value, "n1")` takes the write lock, reads the current counter, adds 1, stores the value, and unlocks. This is both version assignment and the local write, and it counts as ack #1.
3. `client.Replicate(key, entry, peers, W)` starts one goroutine that walks the followers **in order**: POST `/internal/replicate` (the follower sleeps 100 ms, apply-if-newer, 200 OK), then the coordinator sleeps 200 ms, then the next follower.
4. The goroutine signals on a channel the moment `acks >= W`. The handler is blocked on that channel and responds **201** right away.
5. The same goroutine keeps going through the remaining followers. That is the background replication, and nobody waits for it.

| W | acks the client waits for | latency formula | expected | measured on AWS |
|---|---|---|---|---|
| 1 | leader only | 0 | ~0 ms | 1 ms |
| 3 | leader + 2 followers | 100 + 200 + 100 | 400 ms | 404 ms |
| 5 | leader + 4 followers | 4×100 + 3×200 | 1000 ms | 1007 ms |

A follower that gets `/set` answers **421** with `{"leader": LEADER_URL}`.

### Reads, `GET /get` on any node (`api.handleGet`)
- **R = 1**: return the local copy, with no sleep. 404 if the key is missing.
- **R > 1**: read locally, then `pickPeers(R-1)` chooses R-1 random other nodes, and `ReadQuorum` queries them **in parallel**. Each one sleeps 50 ms in `/internal/read`. Return the highest version seen. If fewer than R nodes answered (local included), return 503. Latency ≈ 50 ms plus the slowest of the R-1 calls.
- Configs: (W, R) = (5, 1): reads are local and instant, and the leader has everything. (1, 5): reads touch every node, so they always include the leader, which holds every acked write. (3, 3): the 3 written and 3 read nodes must overlap (3 + 3 > 5).

### Leaderless (ROLE=leaderless on all 5)
- Any node takes `/set` and becomes the **write coordinator**. It runs the same `WriteNew` (counter = local + 1, stamped with its own node id) and the same `Replicate` loop to its 4 peers, with W = N = 5, so it answers after about 1000 ms.
- Reads use R = 1, so a node returns whatever it holds. While a write is replicating, nodes later in the coordinator's peer order still serve the old value. That is the inconsistency window the test shows.

## 2. The tricky bits
- **Version under the lock.** If the leader read the counter, unlocked, and then wrote, two concurrent writes could get the same version. `WriteNew` does read, bump, and write inside a single `Lock()`.
- **Apply-if-newer** (`store.Apply`). Background replications of v3 and v4 can reach a follower in either order, because each write has its own goroutine. Only a strictly newer version is applied, so a key never moves backwards and duplicates are no-ops.
- **Leaderless versions** are `(counter, node)` compared lexicographically (`version.Newer`). Two coordinators that both pick counter 7 tie-break on node id, so every replica keeps the same winner. The cost is that the loser's write is silently lost (LWW). There are no vector clocks, so we can't detect real concurrency or keep siblings.
- **Early ack, background tail.** `Replicate` returns a channel and keeps looping after it has signalled. The channel is buffered (size 1), so the goroutine never blocks on a handler that has already returned.
- **Quorum counting.** `acks` starts at 1 (the local write). There is also a fail-fast check: if `acks + remaining peers < W`, signal `ErrNoQuorum` right away.
- **Parallel reads.** One goroutine per peer, a WaitGroup, then a scan for the max version. Errors don't count as responses.
- **Timeouts.** Every peer call has a 2 s `http.Client` timeout (`PEER_TIMEOUT`). A dead peer fails fast (connection refused). A hung peer costs 2 s and then counts as no ack.
- **Config propagation.** `POST /config {"w","r"}` validates `1 <= w, r <= N`, applies it locally, then broadcasts `/internal/config` to every peer in parallel. That way any node coordinating a read uses the same R. If a peer misses it you get 502, and you should just retry.
- **Reset.** `POST /reset` clears locally and broadcasts `/internal/reset`. The matrix script sleeps 1.5 s first, so background replication from the previous run can't re-insert keys after the reset.

- **Draining response bodies (`cluster.drain`).** This was the one real bug I hit on AWS. At first `send` called `resp.Body.Close()` without reading the body. Go only puts a connection back in the keep-alive pool once the body has been read to EOF, so every replication opened a brand-new TCP connection. Locally it didn't matter. On EC2 the leader built up about 3,900 TIME_WAIT sockets and 18,920 SYN retransmits, new connects to followers stalled, and writes hit the 2 s timeout and returned 503. The kernel log later showed the real mechanism: `nf_conntrack: table full, dropping packet`. Docker loads netfilter connection tracking, and on a 1 GiB t3.micro the table holds only **7,680** entries. Every new connection, plus each TIME_WAIT for its timeout, takes a slot. Once the table is full, every new SYN is dropped, SSH included. Two fixes: reading to EOF before closing (connection reuse, so almost no churn), and `aws_common.sh` raising `nf_conntrack_max` to 524,288 with a 10 s TIME_WAIT conntrack timeout. The failing first attempt is kept in `results/aws/attempt1_before_keepalive_fix.log`.

- **Admission control (`Server.inflight`), the 800-slot cap.** This is a buffered channel used as a semaphore with `MAX_INFLIGHT` = 800 slots.
  - *Who takes and releases it:* `handleSet` takes a slot **before** `WriteNew`. The replication goroutine releases it through the `finished` callback once the *whole* loop is done, background tail included (and also after a 503).
  - *What happens when it's full:* the `s.inflight <- struct{}{}` send **blocks**, so the new write waits in its handler for a slot. Nothing is rejected, dropped or skipped. Every write that gets a slot runs the full loop to all 4 peers, and every write that's waiting eventually gets one. So the cap can't make a follower permanently miss an update, and apply-if-newer is unchanged. The cost is client latency: the W=1/90% write p99 went to 660 ms because clients were queueing for slots.
  - *Why I added it:* with W=1 the client is acked in about 1 ms, so 32 closed-loop workers can push about 800 writes/s. Each write leaves behind a 1 s, 4-RPC background loop, so the backlog grew without bound and the t3.micro leader stalled completely (even SSH timed out).
  - *Why 800:* the cap is roughly the steady-state backlog the leader can carry (about 800 writes/s × about 1 s per loop). It keeps sockets and goroutines bounded while barely slowing the other configs. Those never come close to 800 in flight, because W=5 and W=3 writes hold their client for most of the loop.
  - *Proof:* `TestAdmissionCapBlocksAndLosesNothing` (`internal/api/cluster_test.go`) sends 200 W=1 writes from 20 goroutines through a 2-slot cap. In-flight never exceeds 2, the writes take about 5 s (so they really waited), and all 4 followers end with exactly the leader's latest version of every key, with 0 background failures.
  - *What can still lose an update on a follower:* a peer call that errors or times out after the ack (`background_failures` in `/health`). There's no retry, read-repair or anti-entropy, and that's unrelated to the cap. Retrying with the same version would be safe, because apply-if-newer makes it idempotent.
  - *Ops:* `/health` reports `inflight_replications`, and the matrix script waits for it to reach 0 before `/reset`. An alternative design is to shed load (return 503 when full), which keeps latency low but makes clients retry. I chose blocking because it never loses or rejects a write.

## 3a. What went wrong on AWS and how I fixed it

Neither problem showed up on my laptop. Both only appeared on real EC2 under sustained load.

**1. 503s from connection churn and a full conntrack table (first attempt).**
- *Symptom:* W=5 writes returned 503 after about 2 s, or took 2-4 s. The runs had errors even though every node was up.
- *Why:* `send()` called `resp.Body.Close()` without reading the body. Go's HTTP client only returns a connection to the keep-alive pool once the body has been read to EOF, so every replication RPC opened a **new TCP connection**. The leader built up about 3,900 TIME_WAIT sockets and 18,920 SYN retransmits. The kernel log showed the real limit: `nf_conntrack: table full, dropping packet`. Docker loads netfilter connection tracking, and on a 1 GiB t3.micro that table holds only **7,680** entries. Every new connection, plus every TIME_WAIT for its timeout, takes a slot. Once the table is full, new SYNs are silently dropped, the replicate call hits the 2 s `PEER_TIMEOUT`, the W-th ack never arrives, and `Replicate` signals `ErrNoQuorum`, which becomes a 503.
- *Fix:* `cluster.drain()` reads the body to EOF, then closes it, so connections get reused and churn drops to almost nothing. `aws_common.sh` also raises `nf_conntrack_max` to 524,288 and sets the TIME_WAIT conntrack timeout to 10 s as a safety margin. The re-run had 0 errors. The evidence is in `results/aws/attempt1_before_keepalive_fix.log`.

**2. The leader hung during W=1 at 90% writes (unbounded background replication backlog).**
- *Symptom:* partway through `lf_w1r5_wr90` the leader stopped answering everything, SSH included. A reboot didn't bring it back. I had to stop and start the instance, which gave it a new public IP, so I updated `bin/public_ips`. The aborted run had 239 errors and writes up to 5 s (`results/aws/overload_lf_w1r5_wr90_no_admission_control.json`).
- *Why:* W=1 acks the client after the local write alone, so a worker is free again in about 1 ms and the leader takes writes at hundreds per second. But each acked write still owes a **1 s background loop of 4 sequential RPCs**. Arrivals (about 800 writes/s) times duration (about 1 s) means about 800 or more concurrent loops at steady state, and nothing bounded it. There were thousands of goroutines and sockets, the conntrack table filled again, and memory and CPU on the 1 GiB burstable instance ran out. "Fast" W=1 just moved the replication work off the client's clock onto the leader.
- *Fix:* the 800-slot admission control described in section 2. A write now waits for a slot instead of piling onto the backlog, so overload shows up as backpressure (write p99 of 660 ms) rather than a dead node, and nothing gets dropped. I added `scripts/aws_resume.sh` to re-run only the missing runs. The 7 runs completed before the incident were kept, because they never got close to 800 in flight, so the cap would not have changed them.

## 3. Failures
- **A follower dies in the middle of a W=5 write.** Its replicate call errors or times out, so only 4 acks are possible, and the client gets **503**. But the leader, and the followers before the dead one, *already applied* the value. There is no rollback, so a "failed" write can still become visible. That's the classic ambiguity: 503 means "not guaranteed", not "didn't happen". Real systems fix this with idempotent retries or a commit/2PC step.
- **A follower dies with W=1 or W=3.** The write succeeds as long as enough earlier peers ack. Background failures are logged and counted in `/health` as `background_failures`. The dead node simply stays stale. There is no anti-entropy or read-repair here.
- **The leader dies.** No writes (no election, as the spec allowed). With W=1, any acked write that hadn't reached a follower yet is **lost**.
- **A node dies during a quorum read.** If fewer than R respond you get 503. With R=5, a single dead node makes every read fail. With R=1 reads keep working on the live nodes.

## 4. Where each requirement lives

| Requirement | File / function |
|---|---|
| Store, apply-if-newer, version under lock | `internal/store/store.go`: `Apply`, `WriteNew` |
| Version type, tie-break | `internal/version/version.go`: `Newer` |
| Sequential replication, 200 ms coordinator sleep, early ack, background tail, 503 | `internal/cluster/cluster.go`: `Replicate` |
| 100 ms replica sleep | `internal/api/server.go`: `handleReplicate` |
| 50 ms internal read sleep | `internal/api/server.go`: `handleInternalRead` |
| Parallel quorum read, highest version | `internal/cluster/cluster.go`: `ReadQuorum` |
| 421 from followers | `internal/api/server.go`: `handleSet` |
| `/local_read`, `/config`, `/reset`, `/health` | `internal/api/server.go` |
| Env config, roles | `cmd/kvnode/main.go` |
| Load generator, Zipf + recency buffer, CSV log | `cmd/loadtest/main.go` |
| Staleness (strict and window), plots, tables | `analysis/plot.py`: `staleness`, `main` |
| Section D tests, in-process (5 real nodes over HTTP, spec delays) | `internal/api/cluster_test.go` |
| Admission cap: blocks, loses nothing | `internal/api/cluster_test.go`: `TestAdmissionCapBlocksAndLosesNothing` |
| Integration tests (consistency, local_read window, leaderless window) | `tests/integration/integration_test.go` |
| Unit tests | `internal/*/*_test.go` |
| AWS infra | `terraform/main.tf`, `scripts/aws_*.sh` |

## 5. Likely interview questions
1. **Why is W=5 about 1000 ms and not 4×300 = 1200 ms?** After the 4th ack there is no next peer, so there is no final 200 ms sleep: 4×100 + 3×200.
2. **Why W=3 about 400 ms?** Local ack, then follower 1 (100), sleep (200), then follower 2 (100). That makes 3 acks, so we answer.
3. **Why is R>1 read latency about 50 ms and not (R-1)×50?** The R-1 peer reads run in parallel. Latency is the slowest one, so the tail is set by the slowest of R-1 peers.
4. **Why are reads consistent in all three LF configs?** W + R > N, so every read set overlaps every acked write set. For (5,1) the read node itself holds the write. For (1,5) the reads include the leader.
5. **Then why did the window test see stale data?** `/local_read` skips the quorum on purpose. It shows a single replica's state during the replication loop.
6. **What does W=1 cost you?** Durability. The ack comes before any copy exists, so if the leader crashes, acked writes are gone. Followers also lag by up to about 1.2 s.
7. **What does R=5 cost you?** Availability. One dead node and every read returns 503. Every read also costs about 50 ms plus 4 RPCs.
8. **Leader-coordinated quorum reads?** They're redundant. The leader already has every acked write, so the extra peer reads can only find versions that are older or equal.
9. **How do you stop versions going backwards?** Apply only if strictly newer. Replication is idempotent and order-insensitive.
10. **Leaderless concurrent writes to the same key?** Both may pick the same counter. The node id breaks the tie (LWW), and one update is lost. Vector clocks would detect this and keep both.
11. **Why sequential replication and not parallel?** The spec models it this way. It makes latency linear in W, and it's what creates a long, measurable inconsistency window. Parallel replication would make W=5 about 100 ms.
12. **How is staleness measured exactly?** Offline from the op log. A read is strict-stale if a higher version was acked before it started, and window-stale if a higher-version write was in flight when it started.
13. **Why Zipf + a recency buffer?** Zipf gives hot keys. The buffer makes about 70% of reads hit a key written within roughly K/λ_w seconds, which lands them inside the 0-1.2 s window. The interval plots show the gap distribution.
14. **Why is throughput so different between configs?** It's a closed loop: throughput is about 32 / mean latency. W=5 writes hold a worker for 1 s, so write-heavy W=5 runs drop to about 32 ops/s.
15. **How do nodes find each other on AWS?** Terraform pins private IPs (`cidrhost(subnet, 10+i)`), so every PEERS list is known before boot and passed in as an env var.
