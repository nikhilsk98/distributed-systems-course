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
