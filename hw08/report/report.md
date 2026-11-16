---
title: "HW8: MySQL vs DynamoDB for a Shopping Cart API"
subtitle: "CS6650 Building Scalable Distributed Systems"
author: "Nikhil Shivakumar"
date: "November 2026"
---

**Setup in one paragraph.** One Go + Gin service from HW5, three storage backends behind one interface (`DB_BACKEND=memory|mysql|dynamodb`), deployed on a single 0.25 vCPU Fargate task with Terraform. The endpoints are `POST /shopping-carts`, `GET /shopping-carts/{id}`, `POST /shopping-carts/{id}/items` and, added later, `GET /customers/{id}/shopping-carts`. Every test ran as a one-off Fargate task in the same subnet as the API, so the numbers are service plus database, not my home internet. There were two short AWS sessions: the required 150-op tests (26 min), and follow-up experiments (concurrency ramp, pool stats, partition key, consistency probe, customer history; 57 min, 25 of them dead time while my lab credentials had expired). Both were destroyed and verified with the CLI. Every number below comes from a file in the repo; the charts and extra tables are in the appendix.

# STEP I: MySQL learning notes

**Schema.** `carts(cart_id PK, customer_id, created_at, updated_at)` plus `cart_items` with **`PRIMARY KEY (cart_id, product_id)`**. That composite key is the UNIQUE constraint that turns "add item" into an upsert. Because InnoDB clusters rows by primary key, a cart's items sit together on disk and "items by cart" is one range scan. `(customer_id, created_at)` serves customer history; FK `ON DELETE CASCADE` and CHECK constraints protect integrity. Add-item is one transaction, `UPDATE carts` (0 rows → 404, takes the cart lock) then `INSERT … ON DUPLICATE KEY UPDATE quantity = quantity + new.quantity`. That gives a fixed lock order, no read-modify-write in Go, and 0 lost updates in every concurrency test. The schema never had to change.

**50-item carts don't matter.** On AWS at 10 concurrent sessions, the median GET was **2.47 ms for a 1-item cart and 2.65 ms for a 50-item cart** (DynamoDB: 3.68 vs 3.50 ms). The clustered key does its job, and cart size isn't a cost driver for either database.

**Connection pool: what limits it.** Settings: MaxOpen 20, MaxIdle 10, lifetime 5 min, idle time 1 min. In the first session the sequential test used exactly one connection. So for round two I exposed `db.Stats()` on `/debug/pool`, sampled it every 200 ms during a ramp of 10, 25, 50 and 100 concurrent sessions, and re-ran the 100-session level at pool sizes 10 and 40:

| Sessions (pool) | Calls/s | Pool at cap | Waits per call | Avg wait | API CPU |
|---|---|---|---|---|---|
| 10 (20) | 671 | 0% of samples | 0 | 0 ms | 24% of a core |
| 25 (20) | 717 | 50% | 0.34 | 5.8 ms | 24% |
| 50 (20) | 824 | 98% | 0.98 | 22.4 ms | 25% |
| 100 (20) | 816 | 97% | 0.99 | 79.7 ms | 24% |
| 100 (10) | 674 | 97% | 0.995 | 122.1 ms | 24% |
| 100 (40) | 898 | 96% | 0.97 | 35.1 ms | 25% |

The pool saturates from 25 sessions up, and by 50 almost every call queues for a connection. But it isn't the real limit. **Doubling the pool to 40 only bought 10% more throughput, and the app's CPU was pinned at its 0.25 vCPU quota at every level** (CloudWatch ECS CPU max 99.5%). It isn't MySQL either: RDS CPU peaked at **22.5%**, `Max_used_connections` was 42 of `max_connections` = 61, and there were 0 InnoDB row-lock waits. So the order of limits on this setup is **app CPU first, then pool size, then max_connections (not reached), then RDS CPU (far away)**. One real pool mistake showed up too. MaxIdle 10 < MaxOpen 20 made the pool close and reopen connections whenever in-use dipped: the server's `Connections` counter went 27 → 447 during the ramp. Under steady load MaxIdle should equal MaxOpen. The 61-connection limit also means at most three tasks with a 20-connection pool on a t3.micro.

**In-memory vs MySQL (same API and task).** Median 0.74 ms vs 3.68 ms over 150 ops; add_items 0.81 vs 7.20 ms. The ~0.7 ms floor is HTTP plus Go. Persistence costs 2–3 ms per single statement and ~6.4 ms for the transaction, and it buys durability and state shared across tasks.

**What surprised me / what I'd do differently.** A write's cost is round trips: BEGIN/UPDATE/INSERT/COMMIT made add_items the slowest call at 8.46 ms, despite two trivial statements. "Rows affected" means *changed* unless you set `clientFoundRows`, which could have produced rare false 404s. Under load the database was the least busy part of the system. Next time I'd add the pool endpoint before the first deploy and size the app task before blaming the database.

# STEP II: DynamoDB learning notes

**Partition key.** `shopping_cart_id` (Number), no sort key, one item per cart with items embedded as a map. GET is one `GetItem`, add is one atomic `UpdateItem` (`SET items.#pid = if_not_exists(...) + :q`), and create is a conditional `PutItem`. I rejected `customer_id` as the key (a heavy customer would be a hot partition). The real question was ids, because DynamoDB has no AUTO_INCREMENT. My first idea was a counter item, which I'd rejected on paper as a hot key. In round two I built it (`ID_MODE=counter`: `UpdateItem ADD next_id`, then the put) and measured it against random int32 ids, 3,000 creates at 100 concurrent, twice per mode:

| ID mode | Creates/s | P50 | P95 | P99 | Throttles (SDK + CloudWatch) |
|---|---|---|---|---|---|
| random (runs 1, 2) | 566, 567 | 190, 192 ms | 296, 293 ms | 390, 314 ms | 0 |
| counter (runs 1, 2) | 313, 326 | 298, 299 ms | 506, 494 ms | 992, 593 ms | 0 |

Counter ids cost **44% of create throughput and ~107 ms at P50**, with **zero throttles**. At ~320 writes/s the counter item stayed under DynamoDB's documented 1,000 writes/s per partition, so the cost was the second, serial call on a CPU-bound task. At a higher rate it would hit that ceiling, which random ids never do, so random ids plus `attribute_not_exists` stayed. (The evidence is latency, my SDK retry counter and CloudWatch throttle metrics; Contributor Insights is paid.)

**Eventual consistency, measured three ways.** (1) Write then immediate HTTP GET, first session: 0 of 1,240 eventual reads stale. (2) Under load in the ramp: **7 of 1,600 GETs (0.44%)** returned 200 with fewer items than just added, 5 of them at 100 sessions; MySQL had 0 of 2,400. (3) A server-side probe (`/debug/consistency-probe`, write then read inside the service, ~0.3 µs gap): eventual reads were stale **3/3,000 after updates (0.10%) and 27/3,000 after inserts (0.90%)**, all converged within **5.7 and 15.9 ms**; strong reads 0 of 6,000. The window is real but measured in milliseconds, which is why test (1), with an HTTP round trip in the way, missed it.

**Customer history and the GSI trade-off.** MySQL used its existing index: P50 **1.69–1.81 ms** (1 to 50 carts), and a just-created cart was always listed (0/300 misses). DynamoDB needed a KEYS_ONLY GSI on `customer_id` + `created_at` (one small extra write per create): P50 **3.01–3.88 ms**, and **the new cart was missing 68 of 300 times (22.7%)** right after a create, appearing after a median 5.8 ms (max 218 ms), because GSIs update asynchronously and can't be read strongly.

**Key differences from MySQL.**

| | MySQL | DynamoDB |
|---|---|---|
| Data model | 2 normalized tables, joined on read | 1 item per cart, items embedded as a map |
| Add item | transaction: UPDATE cart + INSERT…ON DUPLICATE KEY | one atomic `UpdateItem` expression |
| Ids | AUTO_INCREMENT | random int32 + conditional put |
| Missing cart on add | UPDATE matched 0 rows → 404 | ConditionalCheckFailed → 404 |
| Ad-hoc queries | any SQL; history used an existing index | only what the keys allow; history needed a GSI |
| Connection handling | pool to size (20/task, 61 server-wide) | stateless HTTPS; SDK retries, idle-connection pool |
| Schema changes | migration file applied on startup | none; attributes just appear |
| Provision time | 5m38s / 5m06s | 16 s / 29 s (with GSI) |

**SQL vs NoSQL trade-offs I ran into.**
- DynamoDB made me fix my queries *before* my data model. Customer history was free in MySQL and a GSI project in DynamoDB.
- One atomic `UpdateItem` replaced a four-round-trip transaction (add_items 42% faster), but only because the cart is a single item. Anything spanning entities is MySQL's strength.
- MySQL has to be sized (instance, `max_connections`, pool) and was cheap in app CPU per call. DynamoDB had nothing to size but cost ~1.5× the app CPU per call.
- MySQL is read-your-writes; DynamoDB's table is stale for milliseconds, and its GSI for longer.

**What surprised me.** The counter never throttled; the double call hurt more than the hot key. And under load, DynamoDB's server latency stayed at 0.8–1.7 ms (GetItem) while my clients saw 100–190 ms, all of it queueing in my 0.25 vCPU task.

# STEP III: Comparison report

## Data verification

![`analysis/verify.py` output: both files have 150 operations (50/50/50) with identical schemas; combined_results.json has 300 records with a `database` field.](../screenshots/verification.png)

## Performance comparison (the required 150-operation test)

**Data source: `combined_results.json`** (computed by `analysis/analyze.py`; percentiles use linear interpolation).

| Metric | MySQL | DynamoDB | Winner | Margin |
|---|---|---|---|---|
| Avg Response Time (ms) | 5.14 | 4.79 | DynamoDB | 0.34 ms (6.7% lower) |
| P50 Response Time (ms) | 3.68 | 4.45 | MySQL | 0.76 ms (17.2% lower) |
| P95 Response Time (ms) | 8.21 | 6.02 | DynamoDB | 2.19 ms (26.7% lower) |
| P99 Response Time (ms) | 18.03 | 8.53 | DynamoDB | 9.50 ms (52.7% lower) |
| Success Rate (%) | 100.0 | 100.0 | Tie | 0 |
| Total Operations | 150 | 150 | | |

| Operation | MySQL Avg (ms) | DynamoDB Avg (ms) | Faster By |
|---|---|---|---|
| CREATE_CART | 4.35 | 6.42 | MySQL by 2.07 ms (32.2%) |
| ADD_ITEMS | 8.46 | 4.88 | DynamoDB by 3.58 ms (42.3%) |
| GET_CART | 2.60 | 3.08 | MySQL by 0.48 ms (15.6%) |

**Reading it.** One sequential client, so this measures per-call cost. MySQL wins single-statement calls: a persistent binary connection beats a signed HTTPS request (P50 −0.76 ms, GET −0.48 ms). DynamoDB wins the read-modify-write by 42%, because one `UpdateItem` replaces a four-round-trip transaction, and that's where its tighter P95/P99 comes from. The create gap is mostly DynamoDB's cold first request (95 ms). Without each run's first request, the create averages are 3.96 vs 4.60 ms. Both are ~10× under the 50 ms target. **How sure can I be with 50 samples per operation?** A 10,000-resample bootstrap of the MySQL − DynamoDB mean difference gives 95% CIs of [+2.32, +5.75] ms for add_items and [−0.76, −0.24] ms for get_cart, so those two differences are real. For create_cart ([−6.17, +0.42] ms) and the overall average ([−1.26, +1.63] ms) the CI contains zero, so the 0.34 ms "DynamoDB wins on average" is not distinguishable from a tie (`analysis/tables.md`).

## What changes under concurrency (supporting evidence)

The ramp ran 200 sessions per level, each one create, 50 adds and two GETs (Appendix B):

| Sessions | MySQL calls/s | DynamoDB calls/s | MySQL P50 add / GET-50 | DynamoDB P50 add / GET-50 |
|---|---|---|---|---|
| 10 | 671 | 446 | 8.4 / 2.6 ms | 5.7 / 3.5 ms |
| 25 | 717 | 522 | 12.7 / 4.1 ms | 13.2 / 6.1 ms |
| 50 | 824 | 549 | 80.1 / 11.0 ms | 96.2 / 84.9 ms |
| 100 | 816 | 549 | 98.0 / 78.0 ms | 190.3 / 106.0 ms |

Neither database was the bottleneck: RDS CPU was at most 22.5%, and DynamoDB had 0 throttles with flat server latency. The 0.25 vCPU app task was at its quota for both. Because of that, the run shows the CPU cost per call of each client. MySQL served **816 calls/s on 0.25 vCPU (~0.31 ms of CPU per call)**, while the DynamoDB SDK managed **549 (~0.46 ms per call)**, since every request is SigV4-signed HTTPS with JSON. So at equal app size, MySQL had 49% more throughput and lower medians from 25 sessions up. DynamoDB's add_items advantage only held at 10 sessions. P99s at 10 sessions were 52–61 ms (MySQL) and 84–87 ms (DynamoDB). Those tails come from CPU-quota pauses, which show up as ~100 ms steps in the latency CDFs, not from the databases. Neither run had an HTTP error.

## Consistency model impact

- **How often stale?** MySQL: never (one primary, read-your-writes). DynamoDB eventual reads: 0.10–0.90% in the probe, 0.44% of read-after-add GETs under load, all converged within 16 ms; strong reads were never stale. The GSI missed a brand-new cart 22.7% of the time.
- **Exposed patterns:** "add to cart → show cart" (seen in the ramp), "create cart → list my carts" (the GSI), and anything that reads and then acts (checkout totals). Concurrent increments were *not* exposed: both databases do the arithmetic server-side, and neither lost an update.
- **ACID vs eventual:** MySQL gives multi-statement, multi-table transactions. DynamoDB gives single-item atomicity, which covers a cart that is one item. Cart + inventory together would need `TransactWriteItems` (double cost, 100-item limit) or MySQL.
- **Designing for it:** return the new cart from the write (`ReturnValues=ALL_NEW`) so the UI never re-reads, use `ConsistentRead=true` at checkout (my API supports it per request), and don't build "my carts" UX that expects a cart to show up instantly in a GSI.

## Resource efficiency and scaling

| | MySQL (db.t3.micro) | DynamoDB (on-demand) |
|---|---|---|
| Under 100 sessions | RDS CPU ≤ 22.5%, 20 connections, 0 lock waits | 0 throttles, GetItem 0.8–1.7 ms server-side |
| Hard limits I hit or measured | pool of 20 saturated; `max_connections` 61 caps tasks × pool | none hit; counter key ~320 writes/s, below the 1,000/s partition limit |
| App CPU per call | ~0.31 ms | ~0.46 ms |
| Provision time | 5m38s / 5m06s | 16 s / 29 s (with GSI) |
| Idle cost | instance-hours, used or not | storage only |

Rough cost from list prices (an estimate, not a bill): both sessions together cost cents. RDS bills ~$12/month even at zero traffic, while DynamoDB bills per request (the second session's ~85k write units come to roughly $0.05). The important difference is how each one scales. MySQL scaling needs a plan: pool × tasks ≤ 61 on this instance, then a bigger instance, replicas or sharding. DynamoDB stayed flat with nothing to plan, but every call costs more app CPU, so it needs a bigger app tier for the same throughput.

## Scenario recommendations

- **A: Startup MVP (100 users/day, 1 dev, tight budget): MySQL.** Both are far under capacity. MySQL answered customer history with an existing index (1.7 ms, always consistent), where DynamoDB needed a new GSI that was stale 22.7% of the time right after a create. Queries will change weekly. The free-tier t3.micro removes DynamoDB's idle-cost edge.
- **B: Growing business (10K users/day, 5 devs, new features): MySQL for the core.** A few requests per second is nothing for a t3.micro, which used at most 22.5% CPU at ~820 calls/s. Five developers adding reports and joins benefit from SQL, FKs and CHECKs. If carts become a hot path, move only carts to DynamoDB.
- **C: High-traffic events (1M spike, revenue-critical): DynamoDB for carts, with a bigger app tier.** At the database level it's the safer bet: no connection budget (the t3.micro caps at 61), 0 throttles, flat server latency, and a 42% faster add at low load. My ramp also showed the catch: the DynamoDB client used ~1.5× the app CPU per call, so scale the service tier with it. Pre-warm or provision before a known spike, and use random ids (the counter design cut create throughput by 44%).
- **D: Global platform: DynamoDB global tables for carts/sessions, relational for orders.** Multi-region multi-writer isn't something single-writer RDS does. I only measured one region, and the eventual-consistency numbers above get worse across regions (last writer wins). That's fine for carts, not for money.

## Recommendation

**Shopping carts: DynamoDB, with two conditions the new data added.** On the required test it had the tighter tail (P95 −2.19 ms, P99 −9.50 ms) and the 42% cheaper add_items; MySQL won the median by 0.76 ms and GET by 0.48 ms. It needs no pool, no migrations and no startup ordering, and the database tier scaled with nothing to tune. The two conditions: (1) budget ~1.5× the app CPU per call compared with MySQL; (2) handle the millisecond staleness window by returning the cart from the write or reading strongly when it matters. If the product needs "show me my carts" right after creating one, or any cross-entity transaction, I'd choose MySQL. That's the scenario where the new experiments made MySQL look better than my first report said.

**Polyglot:** carts → DynamoDB (one item per key, atomic update, TTL for abandonment); sessions → DynamoDB with TTL; product catalog → MySQL plus a cache (filters, joins, sorting); order history → MySQL (multi-table ACID, FKs, reporting).

## Learning notes: STEP III

**What surprised me.** The winner flipped with load. On a single client DynamoDB looked more predictable; at 100 sessions, on the same tiny task, MySQL moved 49% more calls because its client is cheaper. Consistency effects I couldn't catch in 2,000 tries appeared once I removed the HTTP gap or added load.

**What failed and what I changed.** No schema had to change. The things I got wrong: the MaxIdle < MaxOpen churn; my first consistency test, whose read gap was longer than the staleness window; and my assumption that the database would be the bottleneck. The Learner Lab session also expired mid-run, so now I check the lab timer before `terraform apply` (all in `notes/journey.md`).

**What I'd tell another student.** Measure from inside AWS. Expose your pool stats. Watch your app's CPU before blaming the database. Count round trips. And when a test finds nothing, change the test before concluding there's nothing to find.

# Appendix A: First-session charts (150-op test, CloudWatch)

![Response time distribution per database, overall and per operation (log scale).](../screenshots/analysis/latency_boxplot.png)

![Average per operation (bars) with P95 (ticks).](../screenshots/analysis/per_operation_avg.png)

![Every request in order. Both runs start with a slow first request; MySQL's add_items band sits above everything else.](../screenshots/analysis/latency_over_time.png)

![Median response time, in-memory vs MySQL, same service and test (`analysis/inmemory_vs_mysql.md`).](../screenshots/analysis/inmemory_vs_mysql.png)

![RDS DatabaseConnections, first session: 1 during the sequential load test, 10 during the 10-writer consistency bursts.](../screenshots/mysql/rds_connections.png)

![RDS CPUUtilization, first session (4.3–7.0% during tests; the 37%/32% points are instance boot).](../screenshots/mysql/rds_cpu.png)

![DynamoDB SuccessfulRequestLatency by operation, first session.](../screenshots/dynamodb/ddb_latency.png)

![DynamoDB consumed read/write capacity per minute, first session.](../screenshots/dynamodb/ddb_consumed_capacity.png)

# Appendix B: Second-session charts and tables

![Concurrency ramp: P50 (solid) and P99 (dashed) per operation at 10/25/50/100 concurrent sessions; the 1-item and 50-item GET panels answer the cart-size question.](../screenshots/extra/ramp_latency.png)

![Ramp throughput (API calls per second) vs concurrent sessions. Both level off when the 0.25 vCPU task hits its CPU quota.](../screenshots/extra/ramp_throughput.png)

![MySQL pool from `/debug/pool` (200 ms samples): connections in use vs MaxOpenConns, pool waits per second, and the API's own CPU. Shaded = a ramp level running.](../screenshots/extra/pool_stats.png)

![Partition key experiment: create_cart percentiles and CDF, random vs counter ids, two runs each, 3,000 creates at 100 concurrent. The CDF shelves near 100/200/300 ms match CPU-quota periods.](../screenshots/extra/partition_key.png)

![RDS CPU during the MySQL ramp: at most 22.5% (1-minute average).](../screenshots/extra/cloudwatch_mysql/rds_cpu.png)

![RDS DatabaseConnections during the ramp: 20 = the pool cap.](../screenshots/extra/cloudwatch_mysql/rds_connections.png)

![ECS service CPU, second session: ~99% of the 0.25 vCPU reservation during every load phase.](../screenshots/extra/cloudwatch_dynamodb/ecs_cpu_memory.png)

![DynamoDB server-side latency, second session (ramp, history, probe, bursts).](../screenshots/extra/cloudwatch_dynamodb/ddb_latency.png)

![DynamoDB throttles, second session: no datapoints (zero) in either id mode.](../screenshots/extra/cloudwatch_dynamodb/ddb_throttles.png)

The full extra tables (every ramp level and op, pool deltas, probe and history details) are in `analysis/extra_tables.md`, generated by `analysis/extra_analysis.py` from `results/aws_extra/`.

# Appendix C: Official CloudWatch images

Rendered by CloudWatch itself with `aws cloudwatch get-metric-widget-image` (`scripts/cloudwatch_widgets.py`), using the windows in `results/aws_timeline.json`. Shaded bands are test-runner tasks; times are UTC. These cover the same datapoints as my own charts above.

![RDS CPUUtilization, session 1.](../screenshots/cloudwatch_official/s1_rds_cpu.png)

![RDS DatabaseConnections, session 1.](../screenshots/cloudwatch_official/s1_rds_connections.png)

![ECS service CPU, session 1.](../screenshots/cloudwatch_official/s1_ecs_cpu.png)

![DynamoDB server-side latency, session 1.](../screenshots/cloudwatch_official/s1_ddb_latency.png)

![DynamoDB consumed capacity, session 1.](../screenshots/cloudwatch_official/s1_ddb_capacity.png)

![DynamoDB throttling, session 1 (no datapoints = zero).](../screenshots/cloudwatch_official/s1_ddb_throttles.png)

![RDS CPUUtilization, session 2 (MySQL ramp and history).](../screenshots/cloudwatch_official/s2_rds_cpu.png)

![RDS DatabaseConnections, session 2.](../screenshots/cloudwatch_official/s2_rds_connections.png)

![ECS service CPU, session 2 (% of the 0.25 vCPU reservation).](../screenshots/cloudwatch_official/s2_ecs_cpu.png)

![DynamoDB server-side latency, session 2.](../screenshots/cloudwatch_official/s2_ddb_latency.png)

![DynamoDB consumed capacity, session 2.](../screenshots/cloudwatch_official/s2_ddb_capacity.png)

![DynamoDB throttling, session 2, both id modes (no datapoints = zero).](../screenshots/cloudwatch_official/s2_ddb_throttles.png)

# Appendix D: Files

| What | Where |
|---|---|
| Service code (3 backends, debug endpoints, probe) | `src/` |
| MySQL schema / Terraform | `db/mysql/schema.sql`, `terraform/` |
| Required tests | `tests/load_test.py`, `tests/consistency_test.py` |
| Extra tests | `tests/ramp_test.py`, `create_burst.py`, `probe_test.py`, `history_test.py` |
| Required results | `mysql_test_results.json`, `dynamodb_test_results.json`, `inmemory_test_results.json`, `combined_results.json`, `consistency_results.json` |
| Extra results / analysis | `results/aws_extra/`, `analysis/extra_results.json`, `analysis/extra_tables.md` |
| CloudWatch raw data | `metrics/{mysql,dynamodb}/`, `metrics/extra/` |
| Session logs, teardown proof | `results/aws_timeline.json`, `results/teardown_verification.txt`, `results/aws_extra/teardown_verification.txt` |
| Notes | `notes/decisions.md`, `notes/journey.md` |
