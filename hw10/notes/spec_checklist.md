# HW10 spec checklist

Each requirement in the official assignment text, and where it is satisfied. "Report" means `report/hw10_report.pdf` (sources in `report/part{1,2,3}.md`).

## Part I: Readings

| Requirement | Where |
|---|---|
| Chapter 4 review posted as a class-visible Note in the reading folder | Posted on Piazza (not in the repo) |
| TurboQuant write-up connecting course scalability concepts | `docs/turboquant_scalability.pdf` (+ `.md`); condensed in Report §7 |

## Part II-A: KV service

| Requirement | Where |
|---|---|
| In-memory hashtable-as-a-service, no persistence | `internal/store/store.go` (map + RWMutex) |
| `set(key, value)` → 201 Created | `internal/api/server.go`: `handleSet`; test `TestSetGetStatusCodes` |
| Key cannot be empty; empty string is a valid value | `ValidateSet` (`*string` value); `TestValidateSet`, `TestSetGetStatusCodes` |
| `get(key)` → 200 + value, or 404 | `handleGet`; `TestSetGetStatusCodes` |
| Same API for both databases | One binary `cmd/kvnode`, `ROLE` = leader / follower / leaderless |
| Dockerfiles, deployed as in earlier HWs | `Dockerfile`, `deploy/docker-compose.*.yml`, `terraform/main.tf`, `scripts/aws_*.sh` |
| Discoverability: leader knows followers; every leaderless node knows all others | `PEERS` / `LEADER_URL` env; Terraform pins private IPs (`cidrhost(subnet,10+i)`); Report §2 "AWS discoverability" |
| **Leader sleeps 200 ms following each message to a Follower** | `cluster.Replicate`: `time.Sleep(c.CoordDelay)` between consecutive follower messages (`COORD_DELAY` = 200 ms). The ack goes back as soon as the W-th follower acks, so the trailing sleep after the 4th follower would delay nothing observable. Measured 404 ms (W=3) and 1007 ms (W=5); asserted in `TestLeaderFollowerConsistencyAllConfigs`. Report §2 "Delay interpretation" |
| **Follower sleeps 100 ms when it receives the update, before responding** | `api.handleReplicate`: `time.Sleep(s.cfg.PeerDelay)` (100 ms) before `Apply` and the 200 response |
| **Leader `get` does not sleep; a Follower receiving a read from the Leader sleeps 50 ms** | `handleGet` has no sleep. `handleInternalRead` sleeps `ReadDelay` (50 ms) before answering. Any node can coordinate a read (reads may go to any instance), and every node answering `/internal/read` sleeps 50 ms. With R=1 nobody is asked, so nothing sleeps |

## Part II-B: Leader-Follower

| Requirement | Where |
|---|---|
| Endpoints to configure N, R, W | `GET/POST /config {"w","r"}` (broadcast to all peers, validates 1 ≤ w,r ≤ N); N = len(PEERS)+1 = 5. `TestConfigPropagatesToPeers` |
| N = 5: 1 leader + 4 followers | `deploy/docker-compose.leaderfollower.yml`; `terraform/main.tf` (n1–n5) |
| All writes go to the leader; followers reject | Followers return 421 + leader URL (`TestFollowerRejectsWrites`, integration `TestFollowerRejectsWrite`); load tester sends writes only to the leader (`cmd/loadtest`) |
| Reads can go to any instance | Load tester sends LF reads to a random node out of all 5 |
| W=5, R=1 | Replicate waits for 5 acks; R=1 returns the local copy. With W=5, every node holds every acked write, so reading any node is as good as reading the leader |
| W=1, R=5 (read all nodes, return most recent) | Ack after the local write; `ReadQuorum` queries 4 peers in parallel and returns the highest version |
| W=3, R=3 quorum, most recent version | Same code with w=3 / r=3; `ReadQuorum` picks 2 random peers and returns the max version |
| Logical version numbers on KV pairs | `internal/version`: `(counter, node)`; `store.WriteNew` (assigned under the lock), `store.Apply` (apply-if-newer); `store_test.go`, `version_test.go` |

## Part II-C: Leaderless

| Requirement | Where |
|---|---|
| No leader; reads and writes to any node | `ROLE=leaderless`; `deploy/docker-compose.leaderless.yml` |
| W = N, R = 1 | Started with `W=5 R=1` |
| Receiving node becomes Write Coordinator, writes every other node, waits, then 201 | `handleSet` → `WriteNew` with its own node id → `Replicate` with w=5 |
| Read returns the node's own value (inconsistency window acceptable) | `handleGet` with R=1 |

## Part II-D: Testing consistency

Every test exists twice: in-process unit tests (`internal/api/cluster_test.go`: 5 real `Server`s on httptest listeners, real HTTP and the spec delays, run by `go test ./...`), and integration tests against the docker and EC2 clusters (`tests/integration/integration_test.go`). Results: `results/local/unit_tests.txt`, `results/local/tests.txt`, `results/aws/tests.txt`.

| Spec test | Unit test | Integration test |
|---|---|---|
| LF: set to leader; after ack read leader → consistent, for all 3 configs | `TestLeaderFollowerConsistencyAllConfigs` (W5R1, W1R5, W3R3) | `TestLeaderFollowerConsistency` |
| LF: after ack read a follower → consistent, for all 3 configs | same tests (reads every follower) | same |
| `local_read` endpoint returning the node's own value | `handleLocalRead` | — |
| LF: set to leader; within the window `local_read` followers → inconsistency | `TestLeaderFollowerLocalReadWindow` (~104 stale observations) | `TestLocalReadWindow` (W=5 and W=1) |
| LL: write to a random node (coordinator) | `TestLeaderlessInconsistencyWindow` (`rand.Intn(5)`) | `TestLeaderlessWindow` |
| LL: within the window `get` other nodes → inconsistent | same (~104 inconsistent reads) | same |
| LL: after ack read coordinator → consistent | same | same |
| LL: after ack read another node → consistent | same | same |
| (extra) admission cap blocks, never drops | `TestAdmissionCapBlocksAndLosesNothing` | — |

## Part II-E: Load testing

| Requirement | Where |
|---|---|
| Load-test client | `cmd/loadtest/main.go` (closed loop, 32 workers) |
| Local-in-time key generation | Zipf s=1.1 over 1,000 keys + reads from a ring buffer of the 20 most recently written keys with p=0.7. Report §3 "Key generator" |
| Ratios 1/10/50/90% writes × 3 LF + 1 LL configs | 16 AWS runs: `results/aws/*.json`, `*.csv.gz`; table in Report §4 |
| Latency for each request | Per-op CSV: start_ns, end_ns, latency_ms, status, version |
| Stale reads from followers / non-coordinators (client tracks versions) | `analysis/plot.py`: `staleness` (strict and window; follower vs leader, non-coordinator vs coordinator); Report §4 stale table, Figure 5 |
| Graph: latency distribution of reads, showing the long tail | Figures 1–4, rows 1 (histogram + CDF, log x, p50/p95/p99 markers) |
| Graph: latency distribution of writes | Figures 1–4, row 2 |
| Graph: read–write interval distribution for the same key | Figures 1–4, row 3 |
| Methodology: how the generator works | Report §3 "Load generator", "Key generator" |
| Why it guarantees same-key clustering (not just naming the option) | Report §3: the buffer holds keys written in the last ≈ K/λ_w ≈ 0.7 s, inside the 0–1.2 s window; Zipf mass on hot keys. Verified empirically: 83–87% of reads within 1.2 s of a same-key write |

## Deliverables

| Deliverable | Where |
|---|---|
| Code in GitHub + repo URL | <https://github.com/nikhilsk98/distributed-systems-course/tree/main/hw10> |
| Leader-Follower code, Leaderless code | `cmd/kvnode`, `internal/{api,cluster,store,version}` |
| Load tester | `cmd/loadtest` |
| Dockerfiles + other config | `Dockerfile`, `deploy/`, `terraform/`, `scripts/`, `Makefile` |
| Unit tests that "prove" it works | `internal/*/*_test.go`, `tests/integration` |
| PDF report: graphs per ratio for reads, writes, intervals | Report Figures 1–4 |
| Discussion with reasoned analysis (not just describing graphs) | Report §5 (latency model, crossover at ≈ 4.9% writes, staleness mechanism, CAP) |
| Best LF config per ratio | Report §5: (5,1) at 1%; (1,5) at 10/50/90%; (3,3) never fastest, best for availability |
| Which database for which application | Report §6 |
| TurboQuant write-up | Report §7 + `docs/turboquant_scalability.pdf` |
| AI-assistance disclosure | Report §8 |

## Mock interview prep

| Requirement | Where |
|---|---|
| How N/R/W cases work end to end, tricky bits, error handling, handover to a friend | `notes/handover.md` §1–4 |
| Admission cap behaviour and reasoning | `notes/handover.md` §2; Report §2 |
| What went wrong on AWS and how it was fixed | `notes/handover.md` §3a; Report §5 |
| Likely questions | `notes/handover.md` §5 |
