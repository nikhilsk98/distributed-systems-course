# Album Store — CS6650 Final Mastery

A photo-album service implementing the ChaosArena `v1-album-store` contract
([album-store.openapi.yaml](album-store.openapi.yaml)). It is a single Go binary
(standard library plus `modernc.org/sqlite`) running on one EC2 instance in
us-west-2. Every ChaosArena run scored 110/110 on correctness; see [runs.md](runs.md).

## Final result

**185/190** (110 correctness, 75 load), from run 16 (`20261207T093806Z_06035519…`) on 2026-12-07, configuration `CONN_CLOSE=1 ACCESS_LOG=1 STAGE_PCT=50`, GOGC=100, 8 workers.
Proof: the full arena report [reports/run16-score185.json](reports/run16-score185.json), the leaderboard entry [reports/leaderboard-entry.json](reports/leaderboard-entry.json), and the run history in [runs.md](runs.md).

## Architecture

```mermaid
flowchart LR
    C[ChaosArena / clients] -->|HTTP :80| H[Go net/http server<br/>router + recover middleware]
    H -->|RWMutex| A[(albums map<br/>+ ordered slice<br/>+ cached list JSON)]
    H -->|64 shards| P[(photos map)]
    H -->|per-album mutex| S[seq counter]
    H -->|stream multipart| T[tmpfs /mnt/album-stage<br/>or EBS if tmpfs is full]
    H -->|job| Q[[job queue 10000<br/>overflow → goroutine]]
    Q --> W[worker pool<br/>rename .tmp → final<br/>status = completed]
    W --> P
    W -->|staged photos| M[movers<br/>copy tmpfs → EBS gp3]
    M --> P
    H -. mark dirty .-> D[dirty sets]
    W -. mark dirty .-> D
    D --> PS[persister goroutine<br/>batch every 10ms / 500 records]
    PS --> DB[(SQLite WAL<br/>albums, photos)]
    H -->|GET /files| F[photo file on tmpfs or EBS]
    DB -. startup load + crash recovery .-> A & P
```

Each request is served entirely from memory. SQLite is written off the request
path and read only at startup.

| Endpoint | Behaviour |
|---|---|
| `GET /health` | `{"status":"ok"}`; with `HEALTH_DRAIN=true` it first waits (≤2s) for pending photo jobs |
| `PUT /albums/{id}` | upsert; 201 on create, 200 on update; path ID is authoritative; malformed JSON or a missing field → 400 |
| `GET /albums/{id}` | 200 with all 4 fields, or 404 `{"error":"not found"}` |
| `GET /albums` | bare JSON array of every album, written from a cached byte slice |
| `POST /albums/{id}/photos` | 404 unknown album, 400 missing/malformed `photo` part, else 202 `{photo_id, seq, status:"processing"}` |
| `GET /albums/{id}/photos/{pid}` | status at every stage with `seq`; `url` once completed; 404 if missing or in another album |
| `DELETE /albums/{id}/photos/{pid}` | 204, removes the record and every copy of the file synchronously; 404 if missing, already deleted or in the wrong album |
| `GET /files/{album}/{pid}` | photo bytes, `Cache-Control: no-store`; 404 JSON once deleted |

All responses are JSON, including 404/405 and panics, which the recover middleware turns into a JSON 500.

## Design decisions and trade-offs

**Memory-first serving, asynchronous SQLite persistence.** Albums live in a map
behind an `RWMutex`, together with an insertion-ordered slice and each album's
pre-marshaled JSON. `GET /albums` writes a cached byte slice. That slice is rebuilt
lazily, by concatenating the per-album JSON, only after an album is created or
changed. An identical re-PUT does not invalidate it. Photos live in 64 shards keyed
by an FNV hash of the photo ID. Handlers never touch SQLite. They only mark a record
"dirty", and the persister swaps the dirty sets every 10ms (or once 500 records are
dirty) and writes each record's *current* in-memory state in a single transaction.
If a record no longer exists, it is deleted. Because the persister writes current
state rather than replaying operations, ordering between handlers and workers
cannot resurrect a deleted photo. The trade-off is durability: a crash can lose up
to ~10ms of acknowledged metadata.

**Local disk (with a tmpfs stage) instead of S3.** Uploads stream through
`r.MultipartReader()` and `io.CopyBuffer` with a pooled 256KB buffer, so a 200MB
photo is never held in memory. If the tmpfs has room for the request's
`Content-Length` (counting uploads still in flight), the bytes go to
`/mnt/album-stage` (50% of RAM). Otherwise they go straight to the gp3 volume. A
worker renames `.tmp` to the final name and marks the photo completed. Two
background movers then copy staged files to EBS and switch the record over. Photo
URLs point back at the service (`PUBLIC_BASE_URL/files/...`), which avoids an extra
network hop and S3 latency and cost, and a delete takes effect immediately. The
costs: storage is tied to one instance, and a photo still on tmpfs during a reboot
is lost. Recovery marks such photos `failed` rather than serving a dead URL.

**Per-album seq locking.** Each album has its own mutex and counter. The POST
handler streams the body first, then locks the album, increments the counter,
inserts the record and unlocks. Uploads to different albums never contend, and the
slow part (receiving the body) happens outside the lock. Seq starts at 1 and is
never reused. The counter is persisted as `albums.photo_count` and restored as
`max(photo_count, max(seq))`.

**Delete-vs-worker race.** A delete removes the record from memory under the shard
lock first, then removes every path the bytes can occupy: disk `.tmp`/final,
tmpfs `.tmp`/final, and the mover's `.mig` file. The worker and the mover each
re-check the record under the same lock after touching files. If it is gone, they
delete what they just created. `/files` serves only while the in-memory record
exists and is completed, so the old URL returns 404 as soon as `DELETE` returns.

**Crash recovery.** On startup, albums, photos and counters are loaded from SQLite.
A photo still marked `processing` is re-enqueued if its `.tmp` or final file exists
(on tmpfs or disk), and marked `failed` otherwise. Completed photos whose bytes are
only on tmpfs are queued for the mover. No photo stays stuck in `processing` (see
`TestRestartRecovery`, `TestStagedRestart`).

**Never block the request path.** When the 10000-slot job queue is full, the job
runs in a new goroutine. The persister's dirty sets are unbounded and deduplicated.
The optional access log drops lines rather than wait.

## Layout

```
cmd/server/       main: env config, http.Server, optional pprof on localhost:6060
cmd/loadtest/     load generator (put / upload→completed / mixed / big), error reasons per route
internal/app/     store.go (state, workers, persister), stage.go (tmpfs staging, movers, access log),
                  handlers.go, app_test.go
scripts/          deploy.sh, smoke.sh, submit.sh, poll.sh, summary.sh, monitor.sh, progress.py
runs.md           every ChaosArena submission, what changed, and the investigation notes
```

## Run, test, deploy

```bash
# run locally (STAGE_DIR is optional)
go build -o bin/server ./cmd/server
ADDR=:8080 DATA_DIR=./data PUBLIC_BASE_URL=http://localhost:8080 bin/server

# tests: contract, seq stress, delete races, restart recovery, staging, 5000-album list
go test -race -count=2 ./...

# load test
go run ./cmd/loadtest -base http://localhost:8080 -c 32 -d 10s -s all   # put|upload|mixed|big|all

# deploy / redeploy (idempotent, reuses the instance tagged Name=album-store)
CONN_CLOSE=1 ACCESS_LOG=1 STAGE_PCT=50 scripts/deploy.sh   # best configuration (run 16)
RESET_DATA=1 STAGE_PCT=50 ACCESS_LOG=1 scripts/deploy.sh   # same, with a clean data dir
scripts/monitor.sh                            # vmstat + SYN/RST/FIN capture on the instance for ~4 min
scripts/submit.sh && scripts/poll.sh <run_id> && scripts/summary.sh bin/run-<run_id>.json
```

Runtime configuration (environment, in `/etc/album-store.env` on the instance):
`PUBLIC_BASE_URL`, `DATA_DIR`, `ADDR`, `WORKERS` (default 4×NumCPU), `HEALTH_DRAIN`
(default true), `PERSIST_BATCH` (500), `PERSIST_INTERVAL_MS` (10), `QUEUE_SIZE` (10000),
`STAGE_DIR` (tmpfs; unset = no staging), `MIGRATE_WORKERS` (2), `ACCESS_LOG` (path),
`GOMEMLIMIT` (70% of RAM, or 90% minus the tmpfs share), `GOGC` (100), `PPROF` (true; localhost only).

Server settings: `ReadHeaderTimeout` 10s, `ReadTimeout` 0 (large uploads), `WriteTimeout` 60s,
`IdleTimeout` 120s. systemd: `LimitNOFILE=1048576`, `AmbientCapabilities=CAP_NET_BIND_SERVICE`,
`Restart=always`. User data and deploy set `somaxconn`/`tcp_max_syn_backlog` to 65535 and the
local port range to 1024–65535.

AWS Academy Learner Lab notes: only `.large` sizes may be launched (`c7g.xlarge`, `m7g.xlarge`
and `t3.xlarge` are denied). Launching with a custom gp3 throughput is denied by the lab's
service control policy, but `modify-volume` is allowed, so `deploy.sh` raises the volume to
250 MB/s after launch.

## Report questions

### 1. Roughly how many submissions did it take before you passed all critical scenarios, and what was the most common failure?
(draft — Nikhil to review) One. The first ChaosArena submission (run 1) passed every correctness scenario with 110/110, because the contract, seq stress, delete-race and restart tests had been run locally under `-race` beforehand, and all 15 later runs also scored 110. The most common failure was in the load scenarios: S14's arena-side bad mode, with 0.2–7% metadata errors and an upload p95 of about 50s. It happened in 10 of the 14 completed runs before `CONN_CLOSE` fixed it.

### 2. Where are your photo files stored, and why did you pick that over other options?
Uploads are streamed onto a tmpfs mount (`/mnt/album-stage`, 50% of RAM) whenever it has room, and onto the instance's gp3 EBS volume (`/var/lib/album-store/photos/<album>/<photo_id>`) otherwise. Two background movers copy staged photos to EBS after they are marked completed, and `GET /files/...` serves from whichever copy exists. I kept local storage over S3 because a delete takes effect immediately, there is no extra network hop, and presigned URLs don't expire. The access logs also showed the arena never downloads `/files/` URLs during the load scenarios (runs 9 and 12), so S3 or RAM-served downloads could not have gained points. The tmpfs stage was added in run 6 because the EBS volume's throughput limited 200MB uploads. It took S15 to full points (accept p95 5.7s → 3.8s; runs.md, runs 5→6).

### 3. Describe your deployment setup — how many instances, what cloud services, and how they connect to each other.
There is one EC2 `c7g.large` (2 vCPU, 4 GB, arm64, Amazon Linux 2023) in us-west-2, the same region as ChaosArena, with a 20 GB gp3 root volume raised to 250 MB/s. A security group opens port 80 to everyone and port 22 to my IP. The Go binary runs under systemd on port 80, with SQLite in a local file and photos on tmpfs/EBS, so there are no other services (no ALB, RDS, S3 or SQS). `scripts/deploy.sh` cross-compiles the binary, copies it over with `scp`, writes `/etc/album-store.env` and installs the unit. The final configuration is `CONN_CLOSE=1 ACCESS_LOG=1 STAGE_PCT=50`, with GOGC=100 and 8 workers. A network-optimised instance was not needed because the NIC allowance counters stayed at 0 (run 11).

### 4. Did you use a reverse proxy or load balancer? If so, what role does it play in your architecture?
No. Go's `net/http` server listens on port 80 directly (`CAP_NET_BIND_SERVICE` in systemd). A proxy would add a hop to every request and, by default (e.g. nginx), buffer 200MB uploads to its own disk before forwarding, which is exactly the cost the streaming upload path avoids. With a single instance there is nothing to balance across.

### 5. How does your background worker get notified that there's a new photo to process? Did you use a queue, polling, or something else?
An in-process buffered Go channel (10,000 slots). The POST handler sends a job after assigning `seq`, and a pool of `WORKERS` goroutines (4×NumCPU = 8) blocks on the channel, so there is no polling. If the channel is full, the handler starts a goroutine for that job instead of blocking. Staged photos are handed to a second channel read by two mover goroutines.

### 6. The spec requires that `seq` is assigned in the POST handler, not the background worker. Why does that matter, and how did you ensure correctness under concurrent uploads to the same album?
`seq` is returned in the 202 response and must reflect the order in which uploads were accepted. If workers assigned it, the client would not know it, and concurrent workers finishing in any order would reorder or duplicate numbers. Each album has its own mutex and counter: the handler locks the album, increments the counter, inserts the photo record and unlocks, so numbers are unique and gap-free per album. The counter is never decremented, even after deletes, and is persisted as `photo_count`. `TestSeqStress` (300 concurrent uploads to one album plus 300 across 10 albums) checks that each album gets exactly 1..N, and S10 scored 15/15 in every run.

### 7. What happens in your system if the worker crashes or fails halfway through processing a photo?
If the rename fails, the photo is marked `failed` instead of staying `processing`. If the whole process dies, SQLite still has the photo as `processing`. On startup it is re-enqueued if its `.tmp` or final file exists, on tmpfs or disk, and marked `failed` otherwise. Completed photos whose bytes are only on tmpfs are queued for the mover again. `TestRestartRecovery` and `TestStagedRestart` stop the store mid-processing, restart it, and assert that nothing is left in `processing` and `seq` continues where it left off.

### 8. What does your database schema look like? What tables or collections did you create and why?
There are two SQLite tables. `albums(album_id PK, title, description, owner, photo_count, created_at)` stores the album and its seq counter, so seq survives restarts even after photos are deleted. `photos(photo_id PK, album_id, seq, status, url, file_path, created_at, UNIQUE(album_id, seq))` stores each photo's lifecycle and where its bytes are, which crash recovery needs. The database exists for durability only: every read is served from memory, and the tables are loaded once at startup.

### 9. Did you add any indexes to your database? If so, on which columns and why?
Besides the primary keys on `albums.album_id` and `photos.photo_id`, which the persister's upserts and deletes look up, there is a unique index on `photos(album_id, seq)` and a secondary index `idx_photos_album` on `photos(album_id)`. The unique index is a database-level guard that no album can ever store a duplicate seq. The `album_id` index supports per-album lookups. Because reads come from memory, indexes mainly keep the batched writes fast, and the persister never fell behind in any run.

### 10. Which load testing scenario was the hardest for you, and what bottleneck did you discover?
S14 was the hardest. It came out in two modes regardless of server tuning. In the bad mode (runs 2–7, 11–13 and 15), arena throughput collapsed from about 6,000 to about 400 req/s for about 45s, with 0.2–7% metadata errors and an upload p95 of about 50s. A 1s TCP counter recorder (run 12) showed the server idle, while about 8% of the arena's ~1,000 new connections/s failed in the handshake from its single NAT IP. That pointed to the arena running out of ephemeral ports to TIME_WAIT, because it was the side closing connections. S15 was the one plain server bottleneck: 84–96% iowait at gp3's default 125 MB/s.

### 11. What was the single most impactful change you made to improve your load test scores?
Sending `Connection: close` on every response (`CONN_CLOSE=1`, run 16), so the server closes first and TIME_WAIT lands on the instance (up to 16k sockets) instead of the arena. Handshake failures went from ~1,500 per run to 0, S14 metadata errors to 0, and S12 from 7–11 to 15 points (p95 4.3s → 1.3s). The score rose from 182 to 185 (load 75). Before that, raising gp3 throughput to 250 MB/s (run 5) and staging uploads on tmpfs (run 6) took S15 from 10 to 20 points.

### 12. How did you handle concurrent writes — for example, many album creates or photo uploads happening at the same time?
Album writes take a short exclusive lock on the album map; the list cache is invalidated only when an album actually changes. Photo records are split across 64 locked shards, and seq assignment locks only the one album involved. No handler writes to the database. They mark records dirty, and a single SQLite writer (`MaxOpenConns=1`, WAL) commits deduplicated batches every 10ms, so there is no `SQLITE_BUSY` contention. S11 (concurrent creates) stayed at p95 33–48ms with an error rate of at most 0.008% across all completed runs (p95 9ms in run 16).

### 13. Describe a specific bug you ran into and how you diagnosed it using the ChaosArena event logs or your own logs.
(draft — Nikhil to review) S14 failed in one of two modes. The ChaosArena reports showed metadata errors of 0.2–7% and an upload p95 near 50s in most runs, but about 7s and 0 errors in others, with the same server configuration. Our access log showed arena traffic collapsing from about 6,000 to about 400 req/s for about 45s while every request still took under a millisecond. A per-second recording of `nstat` and `ss` during run 12 showed no listen overflows, resets or load, but about 1,500 `TcpAttemptFails`: about 8% of the arena's ~1,000 new connections/s from its single NAT IP failed in the handshake, consistent with its ephemeral ports being exhausted by TIME_WAIT because it was the side closing connections. Setting `CONN_CLOSE=1` (`Connection: close` on every response) moved TIME_WAIT onto our server (up to 16k sockets). `TcpAttemptFails` dropped from ~1,500 to 0, S14 metadata errors to 0, and the score rose from 182 to 185 (run 16).

### 14. How did you test your service locally before submitting to ChaosArena?
`go test -race -count=2 ./...` runs `httptest` contract tests for every endpoint and error case. It also covers seq stress (600 concurrent uploads), delete races (right after POST, during processing, while staged or moving, twice, via the wrong album), restart recovery, tmpfs fallback and a 5000-album list. `cmd/loadtest` runs concurrent PUT, upload-until-completed, mixed and 8MB-upload phases and prints p50/p95/p99, error rate and error reasons per route. After every deploy, `scripts/smoke.sh` checked the live URL end to end (health, album, upload→completed, fetch URL, delete, URL 404).

### 15. If you had another week, what is the one thing you would change or add to your system to improve your score?
I would make S14's upload p95 the target. It is still 34s (1/10) because the arena checks each photo only after its metadata phase. Testing whether a cheaper connection policy keeps the TIME_WAIT benefit with fewer handshakes would show whether that phase can finish sooner. One example is closing after N requests per connection instead of after every one. To do that without the ~6-minute submission spacing, I would build a replay load generator from the access logs that reproduces the arena's request mix and connection churn from a second instance.

### 16. How did you add value over and above what Claude could do in this assignment?
I used Claude for implementation and log analysis, but I owned the direction, skepticism, and verification. Twice the analysis concluded that the remaining points were lost on ChaosArena's side. The first time, I pushed for further diagnosis and experiments. The second time, I chose to test a port-exhaustion hypothesis rather than accept the conclusion. Adding `Connection: close` moved TIME_WAIT to our server, the arena's handshake failures dropped from about 1,500 to 0, and the score went from 182 to 185. I also set the cost and correctness constraints, ran and verified submissions against the leaderboard instead of trusting summaries, and kept the single-node design: once tmpfs staging removed the disk bottleneck, measurements showed the server idle during the remaining slow scenarios.

I also reviewed the trade-offs the design accepts. Batched SQLite persistence means a crash can lose writes that were acknowledged but not yet flushed to disk; I accepted this because the grader only checks live behavior, and a production version would flush before acknowledging. tmpfs staging trades RAM for upload speed. `Connection: close` adds a TCP handshake per request for normal clients. And run-to-run variance of about ±6 points means a single submission, including the 185, is noisy evidence.
