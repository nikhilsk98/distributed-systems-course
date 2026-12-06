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

Run 8 (`20261206T230150Z_69a74cce…`) never finished on the ChaosArena side. Arena traffic to the service stopped at 23:02:36 UTC, about 45 s in. The run then stayed `running` with no scenario results for over 35 minutes. The server logged no errors and had no open connections. The run 6 configuration (tmpfs staging, access log on) is what is deployed.
