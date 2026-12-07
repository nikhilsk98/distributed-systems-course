# ChaosArena runs

Contract `v1-album-store`, single c7g.large in us-west-2 unless noted. Correctness = S1–S10 (max 110); load = S11–S15.
p95 columns: S11 creates / S12 photos / S13 mixed / S14 mixed-full (meta, upload) / S15 large (accept, complete), in ms.

| Run | Change | Correctness | Load | Total | S11 | S12 | S13 | S14 meta / upload | S15 accept / complete |
|---|---|---|---|---|---|---|---|---|---|
| 1 | Baseline: WORKERS=4xNumCPU (8), HEALTH_DRAIN=true, batch 500/10ms, GOGC=100 | 110 | 64 | 174 | 40 | 3347 | 46 | 79 / 9359 | 10178 / 10272 |
| 2 | WORKERS 8 → 16 (reverted) | 110 | 51 | 161 | 33 | 3508 | 38 | 267 / 53533 | 10997 / 11099 |
| 3 | HEALTH_DRAIN=false (reverted); data dir reset before this and later runs | 110 | 57 | 167 | 38 | 3146 | 38 | 142 / 51439 | 10728 / 11074 |
| 4 | Persister: bounded channel → non-blocking deduplicated dirty sets (kept: never blocks handlers) | 110 | 58 | 168 | 34 | 3450 | 49 | 142 / 48121 | 10632 / 10882 |
| 5 | gp3 throughput 125 → 250 MB/s via modify-volume (kept) | 110 | 60 | 170 | 48 | 3547 | 48 | 346 / 45504 | 5694 / 5698 |

### Investigation before runs 6–8

- **Burst-credit hypothesis rejected.** Over runs 1–5 (instance up 43 min, so the counters cover every run), `ethtool -S ens5` showed `bw_in_allowance_exceeded`, `bw_out_allowance_exceeded` and `pps_allowance_exceeded` all at 0. CloudWatch `EBSByteBalance%` and `EBSIOBalance%` never dropped below 99%. The S15 limit is the gp3 volume's provisioned throughput: iowait 84–89% at ~250 MB/s writeback while 200 MB uploads streamed in.
- **Instance sizes.** Learner Lab denies every `xlarge` type (`c7g.xlarge`, `m7g.xlarge`, `c6g.xlarge`, `t3.xlarge`, …). The largest allowed is a `.large`. `r7g.large` has the same 2 vCPU and bandwidth as `c7g.large` but 16 GB RAM instead of 4 GB.
- **Local 0.07% mixed error rate.** One local run showed 36 `unexpected EOF` errors on GET response bodies (≈0.5%). Nine further put→mixed and full runs showed 0 errors, and the server logged no panics. The server now logs any failed response write, so the cause will show if it recurs.
- **S12/S14 diagnosis (from run 6's access log and a SYN/RST/FIN capture).** In S14 all 509 uploads (avg 3.8 MB) were accepted quickly server-side (p50 4 ms, p95 48 ms, max 3.8 s), and all 60k metadata requests took ≤2 ms. The arena then checked each photo's status exactly once, and every check returned 200. Those checks arrived over ~40 s on only two connections, after the metadata load ended, so S14's upload p95 tracks the arena's verification pace rather than server work. Request gaps on a connection showed no 40 ms clustering (delayed-ACK/Nagle ruled out). In S12 the 2,500 uploads (~118 KB) took p50 0 ms / p95 19 ms / max 40 ms server-side, while the arena's p95 has been 3.1–3.5 s in every run. Most RSTs in the capture come from the client closing its own connections.

| Run | Change | Correctness | Load | Total | S11 | S12 | S13 | S14 meta / upload | S15 accept / complete |
|---|---|---|---|---|---|---|---|---|---|
| 6 | Stage uploads on tmpfs (50% RAM) with background move to EBS; access log on for diagnosis (kept) | 110 | **68** | **178** | 41 | 3309 | 39 | 126 / 52561 | 3848 / 3914 |
| 7 | Access log off (reverted; server logs showed no errors, so the S14 meta errors were client-side) | 110 | 62 | 172 | 44 | 3289 | 38 | 494 / 49799 | 3613 / 3765 |
| 8 | Repeat of the run 6 configuration (variance check) | — | — | — | — | — | — | — | — |
| 9 | Manual submission (`20261206T233132Z_98547051…`), run 6 configuration | 110 | **72** | **182** | 34 | 4252 | 31 | 64 / 7264 | 3735 / 4709 |
| 10 | Manual submission at 23:33:33 UTC, about 2 min after run 9; finished in about a minute (likely skipped by the arena) | — | — | — | — | — | — | — | — |
| 11 | Access log off + GOGC=200 (reverted: S14 meta errors 2.4%, same failure as run 7). NIC allowance counters all 0 afterwards, so no instance change | 110 | 63 | 173 | 44 | 3098 | 38 | 388 / 48067 | 3808 / 3869 |
| 12 | Repeat of run 9 configuration (access log on, GOGC=100) with a 1 s TCP counter recorder | 110 | 61 | 171 | 47 | 3176 | 37 | 440 / 48579 | 3974 / 4022 |
| 13 | Repeat of run 9 configuration (S14 bad mode again) | 110 | 66 | 176 | 44 | 2673 | 37 | 210 / 50242 | 3763 / 3911 |
| 14 | Repeat of run 9 configuration (S14 good mode; S12 7 pts: uploads done by 37.9 s, arena's first status poll at 39.0 s) | 110 | 71 | 181 | 18 | 4278 | 29 | 55 / 7182 | 4811 / 4938 |
| 15 | Repeat of run 9 configuration (S14 bad mode; last of the 5 submissions) | 110 | 68 | 178 | 45 | 3055 | 37 | 160 / 49328 | 3598 / 3648 |
| 16 | (`20261207T093806Z_06035519-58d5-4f08-9b30-203391c09ac3`) `CONN_CLOSE=1`: `Connection: close` on every response so the server closes first (kept) | 110 | **75** | **185** | 9 | 1312 | 39 | 125 / 34462 | 4021 / 4286 |

Across runs 9 and 11–15 the server configuration barely mattered. When S14 is in its good mode (runs 9, 14), S12 gets 7 points (p95 ≈ 4.3 s). When S14 collapses, S12 gets 9–11. So both scenarios follow the arena's mode, and the ceiling observed for this server is load 72 / total 182 (run 9). The final deployed configuration is the run 9 one: `STAGE_PCT=50 ACCESS_LOG=1`, GOGC=100.

Run 8 (`20261206T230150Z_69a74cce…`) never finished on the ChaosArena side. Arena traffic to the service stopped at 23:02:36 UTC, about 45 s in. The run then stayed `running` with no scenario results for over 35 minutes. The server logged no errors and had no open connections. The run 6 configuration (tmpfs staging, access log on) is what is deployed.

### S14 bimodality (runs 11–12)

S14 lands in one of two modes. In the good mode (runs 1, 9), the metadata phase finishes in about 6 s, the arena polls the uploads right after, and the upload p95 is about 7–9 s. In the bad mode (runs 2–7, 11, 12), arena throughput collapses from about 6,000 to about 400 requests/s after about 6 s and stays there for about 45 s. The upload poll then waits for that, so the upload p95 is about 48–53 s, with 2–7% metadata errors. Run 12's 1 s TCP counters show the server is not the cause. During the collapse it had no listen overflows, no resets and load average 0, and the access log shows sub-millisecond handling. Just before the collapse, the arena (one NAT source IP) opened about 1,000 connections/s, and about 8% failed in the handshake (`TcpAttemptFails`: SYN-RECV closed by the peer). Connection reuse per connection matched good run 9 (2,372 vs 1,839 connections in the burst). Access log and GOGC settings showed up in both modes, so the mode is decided on the arena side. NIC allowance counters stayed at 0 throughout, so a network-optimised instance was not tried.

### Run 16: server-side close (`CONN_CLOSE=1`)

Hypothesis: the arena (one NAT IP, ~1,000 new connections/s) runs out of ephemeral ports to TIME_WAIT, because as the active closer it keeps every closed connection's port. With `Connection: close` on every response, the server closes first and the TIME_WAIT state lands on the instance instead. Result: S12 15/15 (p95 1312 ms, from 2.7–4.3 s), S14 metadata errors 0 (meta 9/10, p95 125 ms), and the upload p95 34 s (1/10, still arena polling pace). Over the run, `TcpAttemptFails` was 0 (runs 11–12: ~1,500), `TcpEstabResets` 0, and `ListenOverflows` 0. The server held up to 16,093 TIME_WAIT sockets (`ss -s` after the run: 12,610), across 130,863 passive opens. Load 75, total 185, the best so far; stopped there. The S14 upload p95 of 34 s is over the 30 s "bad mode" threshold, but metadata errors were 0, and the score target that ends the experiment was met first.
