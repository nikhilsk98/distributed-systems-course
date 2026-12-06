# Album Store — CS6650 Final Mastery

A photo-album service implementing the ChaosArena `v1-album-store` contract
([album-store.openapi.yaml](album-store.openapi.yaml)). It is a single Go binary
(standard library plus `modernc.org/sqlite`) running on one EC2 instance in
us-west-2. Every ChaosArena run so far scored 110/110 on correctness; the best total
is 174 (see [runs.md](runs.md)).

## Architecture

```mermaid
flowchart LR
    C[ChaosArena / clients] -->|HTTP :80| H[Go net/http server<br/>router + recover middleware]
    H -->|RWMutex| A[(albums map<br/>+ ordered slice<br/>+ cached list JSON)]
    H -->|64 shards| P[(photos map)]
    H -->|per-album mutex| S[seq counter]
    H -->|stream multipart| T[data/photos/album/id.tmp]
    H -->|job| Q[[job queue 10000<br/>overflow → goroutine]]
    Q --> W[worker pool<br/>rename .tmp → final<br/>status = completed]
    W --> P
    H -. mark dirty .-> D[dirty sets]
    W -. mark dirty .-> D
    D --> PS[persister goroutine<br/>batch every 10ms / 500 records]
    PS --> DB[(SQLite WAL<br/>albums, photos)]
    H -->|GET /files| F[final photo files]
    DB -. startup load + crash recovery .-> A & P
```

Each request is served entirely from memory. SQLite is written off the request
path and only read at startup.

| Endpoint | Behaviour |
|---|---|
| `GET /health` | `{"status":"ok"}`; with `HEALTH_DRAIN=true` it first waits (≤2s) for pending photo jobs |
| `PUT /albums/{id}` | upsert; 201 on create, 200 on update; path ID is authoritative; malformed JSON or a missing field → 400 |
| `GET /albums/{id}` | 200 with all 4 fields, or 404 `{"error":"not found"}` |
| `GET /albums` | bare JSON array of every album, written from a cached byte slice |
| `POST /albums/{id}/photos` | 404 unknown album, 400 missing/malformed `photo` part, else 202 `{photo_id, seq, status:"processing"}` |
| `GET /albums/{id}/photos/{pid}` | status at every stage with `seq`; `url` once completed; 404 if missing or in another album |
| `DELETE /albums/{id}/photos/{pid}` | 204, removes record and files synchronously; 404 if missing/already deleted/wrong album |
| `GET /files/{album}/{pid}` | photo bytes, `Cache-Control: no-store`; 404 JSON once deleted |

All responses are JSON, including 404/405 and panics, which the recover middleware turns into a JSON 500.

## Design decisions and trade-offs

**Memory-first serving, asynchronous SQLite persistence.** Albums live in a map
behind an `RWMutex`, together with an insertion-ordered slice and each album's
pre-marshaled JSON. `GET /albums` writes a cached byte slice. That slice is rebuilt
lazily, by concatenating the per-album JSON, only after an album is created or
changed. An identical re-PUT does not invalidate it. Photos live in 64 shards keyed
by an FNV hash of the photo ID, so readers and the workers rarely contend. Handlers
never touch SQLite. They only mark a record "dirty", and the persister swaps the
dirty sets every 10ms (or once 500 records are dirty) and writes each record's
*current* in-memory state in a single transaction. If a record no longer exists, it
is deleted. Because the persister writes current state rather than replaying
operations, ordering between handlers and workers cannot resurrect a deleted photo.
The first version used a bounded channel of ops, which could block every handler if
SQLite stalled behind a saturated disk. Run 4 replaced it with unbounded,
deduplicated dirty sets. The trade-off is durability: a crash can lose up to ~10ms
of acknowledged metadata. That is acceptable for this workload and is the price of
sub-millisecond writes.

**Local disk instead of S3.** Uploads stream straight to the instance's gp3 volume
through `r.MultipartReader()` and `io.CopyBuffer` with a pooled 256KB buffer, so a
200MB photo is never held in memory. Photo URLs point back at the service
(`PUBLIC_BASE_URL/files/...`). This avoids an extra network hop and S3 request
latency and cost, and a delete takes effect immediately with no presigned URL left
valid. The cost is that storage is tied to one instance and one volume: no
replication, and capacity is limited to the 20GB disk. The ChaosArena runs showed
that disk write bandwidth is the real bottleneck for the large-payload scenario.
Raising gp3 throughput from 125 to 250 MB/s cut S15's p95 from ~10.6s to ~5.7s.

**Per-album seq locking.** Each album has its own mutex and counter. The POST handler
streams the body to disk first, then locks the album, increments the counter,
inserts the photo record and unlocks. Uploads to different albums never contend, and
the slow part (receiving the body) happens outside the lock. Seq starts at 1 and is
never reused. The counter is persisted as `albums.photo_count` and restored as
`max(photo_count, max(seq))`, so deletes and restarts cannot roll it back.

**Delete-vs-worker race.** A delete removes the record from memory under the shard
lock first, then removes the `.tmp` and final files. A worker renames `.tmp` to the
final name, then re-checks the record under the same shard lock. If the record is
gone, the worker deletes the final file and stops. Every interleaving ends with no
file on disk: if the rename comes first, the delete removes the final file; if the
delete comes first, the rename fails or the worker's re-check cleans up. `/files`
also serves a file only while the in-memory record exists and is completed. As a
result, the old URL returns 404 as soon as `DELETE` returns.

**Crash recovery.** On startup, albums, photos and counters are loaded from SQLite.
A photo still marked `processing` is re-enqueued if its `.tmp` (or already-renamed
final) file exists, and marked `failed` otherwise. No photo stays stuck in
`processing` after a restart (see `TestRestartRecovery`).

**Never block the request path.** When the 10000-slot job queue is full, the job
runs in a new goroutine. Persistence never applies backpressure to handlers.

## Layout

```
cmd/server/       main: env config, http.Server, optional pprof on localhost:6060
cmd/loadtest/     concurrent load generator (put / upload→completed / mixed / big)
internal/app/     store.go (state, workers, persister), handlers.go, app_test.go
scripts/          deploy.sh, smoke.sh, submit.sh, poll.sh, summary.sh, progress.py
runs.md           every ChaosArena submission and what changed
```

## Run, test, deploy

```bash
# run locally
go build -o bin/server ./cmd/server
ADDR=:8080 DATA_DIR=./data PUBLIC_BASE_URL=http://localhost:8080 bin/server

# tests (contract, seq stress, delete races, restart recovery, 5000-album list)
go test -race -count=2 ./...

# load test
go run ./cmd/loadtest -base http://localhost:8080 -c 32 -d 10s -s all   # put|upload|mixed|big|all

# deploy / redeploy (idempotent, reuses the instance tagged Name=album-store)
scripts/deploy.sh                          # build for the instance arch, install systemd unit, smoke test
RESET_DATA=1 WORKERS=16 scripts/deploy.sh  # wipe state and override a tuning knob
scripts/submit.sh && scripts/poll.sh <run_id> && scripts/summary.sh bin/run-<run_id>.json
```

Runtime configuration (environment, in `/etc/album-store.env` on the instance):
`PUBLIC_BASE_URL`, `DATA_DIR`, `ADDR`, `WORKERS` (default 4×NumCPU),
`HEALTH_DRAIN` (default true), `PERSIST_BATCH` (500), `PERSIST_INTERVAL_MS` (10),
`QUEUE_SIZE` (10000), `GOMEMLIMIT` (70% of RAM), `GOGC` (100), `PPROF` (true; localhost only).

Server settings: `ReadHeaderTimeout` 10s, `ReadTimeout` 0 (large uploads), `WriteTimeout` 60s,
`IdleTimeout` 120s. systemd: `LimitNOFILE=1048576`, `AmbientCapabilities=CAP_NET_BIND_SERVICE`,
`Restart=always`. User data and deploy set `somaxconn`/`tcp_max_syn_backlog` to 65535 and the
local port range to 1024–65535.

Deployment notes from AWS Academy Learner Lab: `c7g.large` (arm64) is allowed, but launching
with a custom gp3 throughput is denied by the lab's service control policy. `deploy.sh` therefore
launches with default gp3 settings and then calls `modify-volume` to raise throughput to
250 MB/s, which the lab does allow.

## Load-tuning results

The full table is in [runs.md](runs.md). In summary: correctness was 110/110 on every run. Raising
`WORKERS` (8→16) and disabling `HEALTH_DRAIN` both lowered the load score and were reverted.
The non-blocking persister and the gp3 throughput increase were kept. S15 (200MB uploads)
is bound by disk write bandwidth. In S14, after run 1, the instance sat almost idle (~2% CPU)
for ~40s while the arena waited on uploads, so S14's upload latency appears to come from the
client's completion polling rather than server work. No request in that window took more
than 1s server-side.
