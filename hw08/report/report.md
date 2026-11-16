---
title: "HW8: MySQL vs DynamoDB for a Shopping Cart API"
subtitle: "CS6650 Building Scalable Distributed Systems"
author: "Nikhil Shivakumar"
date: "November 2026"
---

# What I built and how I tested it

I added a shopping cart API to my HW5 online store (Go + Gin, ECS Fargate, Terraform). The service has three endpoints: `POST /shopping-carts`, `GET /shopping-carts/{id}` and `POST /shopping-carts/{id}/items`. It has three storage backends behind one interface, `memory`, `mysql` and `dynamodb`, and one env var, `DB_BACKEND`, picks the backend. So the same image, task size, subnet and network path served every test. Switching backends was just `terraform apply -var db_backend=...`.

**How I measured.** The load test (`tests/load_test.py`) runs 50 shopping sessions back to back. Each session creates a cart, adds one product to it, and reads it back: 150 operations, 50/50/50. It uses a fixed random seed, so both databases saw the same customer ids, product ids and quantities. I didn't run it from my laptop, because the Boston → us-east-1 round trip (~20–30 ms) would swamp differences of a few milliseconds. Instead I baked the script into a tiny image and ran it as a one-off Fargate task in the same subnet as the API, then pulled the results out of CloudWatch Logs. So `response_time` here is the service plus the database, measured by a client one network hop away.

**AWS session.** The whole AWS part was one ~26-minute window (04:25–04:51 UTC on Nov 16): apply → MySQL tests → in-memory test → DynamoDB tests → pull CloudWatch metrics → `terraform destroy` → CLI check that nothing was left (`results/teardown_verification.txt`). Everything below was done locally after that. Every number comes from `combined_results.json`, the other result files in the repo, or the CloudWatch JSON in `metrics/`.

# STEP I: MySQL on RDS

## Schema decisions

I used two tables: `carts(cart_id PK, customer_id, created_at, updated_at)` and `cart_items(cart_id, product_id, quantity, added_at, updated_at)` (`db/mysql/schema.sql`).

- **No customers table.** customer_id comes from an identity system I don't own, and no endpoint reads customer data, so the table would be an empty FK target. If this service owned customers, I'd add one.
- **`PRIMARY KEY (cart_id, product_id)` on cart_items.** That's the UNIQUE(cart_id, product_id) constraint. It's what makes "add item" an upsert (adding product 7 twice gives one row with the summed quantity). I made it the *primary* key instead of a surrogate `item_id` because InnoDB stores rows in primary-key order, so a cart's items sit together on disk. "Items by cart" becomes one range scan of the clustered index, and the same index covers the foreign key.
- **Indexes.** Cart by id = PK. Items by cart = PK prefix. Carts by customer = `(customer_id, created_at)`, so "this customer's carts, newest first" reads the index in order with no sort step. Nothing else, because every index slows every insert.
- **Integrity.** `FOREIGN KEY (cart_id) ... ON DELETE CASCADE` means deleting a cart takes its items with it, so orphans can't exist. CHECK constraints (quantity > 0, ids > 0) back up the API validation.
- **`cart_id INT AUTO_INCREMENT`** (signed), because the API's id is int32. MySQL's signed INT max is exactly 2^31−1, so the database can never hand out an id the API can't represent.

**Transactions.** Add-item is one transaction: `UPDATE carts SET updated_at=NOW(6) WHERE cart_id=?` (0 rows → 404), then `INSERT ... ON DUPLICATE KEY UPDATE quantity = cart_items.quantity + new.quantity`. Updating the cart row first takes its row lock. That queues concurrent writers to the *same* cart and always locks cart-then-item, so two writers can't deadlock. Writers to *different* carts don't block each other. The addition happens inside MySQL, so there's no read-modify-write in Go. The concurrency test (20 rounds of 10 parallel writers on one cart) lost **0** updates. GET is one `carts LEFT JOIN cart_items` query. LEFT so an empty cart still comes back as a cart, not a 404.

**Did the first schema meet the requirements?** Yes, and I didn't have to change it. GET averaged **2.60 ms** (P95 2.89 ms) against a 50 ms target. I couldn't test a 50-item cart on AWS (the load test adds one item per cart), so I checked it locally: going from 1 to 50 items moved the median GET from 0.241 to 0.273 ms on MySQL (`results/local/big_cart_check.json`). The clustered key does its job.

## MySQL challenges

Most of the MySQL work wasn't SQL. It was everything around the connection:

- **Startup ordering.** The app starts before the database is ready (locally, MySQL took ~8 s). I made the HTTP server start right away and return **503** until a background loop has connected and applied the schema. That way the task never crash-loops. I tested it by stopping the MySQL container mid-run: requests got 503 in 3–27 ms, and the service recovered by itself when MySQL came back, with the earlier cart still there.
- **Rows matched vs rows changed.** MySQL normally reports an UPDATE that changes nothing as "0 rows affected". If two adds landed in the same timestamp tick, my "cart exists?" check would see 0 and return a false 404. `clientFoundRows=true` makes MySQL count rows *matched*, and DATETIME(6) makes the collision unlikely anyway.
- **Prepared statements cost round trips.** With the Go driver's defaults, `db.Exec(sql, args)` does prepare + execute + close (3 round trips). I prepare the four hot statements once at startup, so each call after warm-up is one round trip, and parameters never touch the SQL text (that's the SQL-injection defense). I also used the `AS new` alias, because `VALUES()` inside ON DUPLICATE KEY UPDATE is deprecated in 8.0.
- **RDS itself** took 5m38s to create, more than everything else combined (all <20 s). It also needed private subnets, a DB subnet group, and a security group that only admits the ECS task group.

**The slowest query wasn't a query.** add_items averaged **8.46 ms**, more than 3× GET (2.60 ms). It's not that either statement is slow. It's round trips: BEGIN, UPDATE, INSERT, COMMIT is four trips to the database, plus the commit's durable log write. CloudWatch shows that write path: WriteIOPS was 4.3, 11.1 and 49.8 in the minutes covering the MySQL tests, against 0.15–1.6 in quiet minutes after boot (Figure 3).

## Connection pool insights

Settings (`src/mysql.go`): **MaxOpen 20, MaxIdle 10, ConnMaxLifetime 5 min, ConnMaxIdleTime 1 min**, dial timeout 3 s, read/write timeouts 5 s, and a 3 s deadline on every request. My reasoning: a db.t3.micro allows roughly 60–90 connections, so 2 tasks × 20 leaves headroom. 5 minutes is far below MySQL's 8-hour `wait_timeout`, and idle extras get handed back after a minute.

What CloudWatch showed (Figure 2): during the sequential load test, RDS had **exactly 1 connection** the whole time. One client means one connection reused 150 times. During the consistency test (10 writer threads + 1 reader), it jumped to **10**, and those 10 were still open in the next datapoint because `MaxIdleConns=10` keeps them warm. It went to 0 when I switched the task to the memory backend. So the pool did what I wanted: it grew with concurrency and never came near the cap of 20. RDS CPU stayed between **4.3% and 7.0%** throughout the tests (the 37% and 32% readings at 04:31–04:32 were the instance finishing its boot, before any test ran).

## Comparison with the in-memory approach

HW5 only had product endpoints, so "in-memory" here means a HW5-style backend (map + `RWMutex`) behind the same cart API, deployed in the same ECS task with `DB_BACKEND=memory` (`inmemory_test_results.json`, 150/150 succeeded).

| Operation | In-memory P50 (ms) | MySQL P50 (ms) | Cost of persistence (P50) |
|---|---|---|---|
| create_cart | 0.85 | 3.68 | +2.83 ms |
| add_items | 0.81 | 7.20 | +6.39 ms |
| get_cart | 0.65 | 2.56 | +1.91 ms |
| all 150 ops | 0.74 | 3.68 | +2.94 ms |

*Source: `analysis/inmemory_vs_mysql.md`. I used medians because both runs' averages are skewed by one cold first request.*

![Median response time, in-memory vs MySQL, same service and test.](../screenshots/analysis/inmemory_vs_mysql.png)

About **0.7 ms** of every request is the HTTP hop and Go service, which is the in-memory floor. MySQL adds about 2–3 ms for single-statement operations and ~6.4 ms for the transaction. What that buys: carts survive restarts (cart 1 from my smoke test was still there after I restarted MySQL), several tasks can share one state, and there are real guarantees about concurrent writes. The in-memory version can only ever run as one task. A second task would have its own separate map.

## CloudWatch (MySQL run)

![Figure 1 – RDS CPUUtilization. Shaded = test runner task running. Each point covers the minute starting at that time.](../screenshots/mysql/rds_cpu.png)

![Figure 2 – RDS DatabaseConnections: 1 during the sequential load test, 10 during the 10-writer consistency bursts, 0 after the task switched to the memory backend.](../screenshots/mysql/rds_connections.png)

![Figure 3 – RDS Read/Write IOPS. The 246 write IOPS at 04:32 is instance boot; the minutes covering the MySQL tests read 4.3, 11.1 and 49.8.](../screenshots/mysql/rds_iops.png)

![Figure 4 – RDS read/write latency (ms), both under ~2.2 ms all session.](../screenshots/mysql/rds_latency.png)

![Figure 5 – ECS service CPU/memory during the MySQL and memory runs.](../screenshots/mysql/ecs_cpu_memory.png)

RDS FreeableMemory stayed between 107 and 121 MB after boot on the 1 GiB instance (`screenshots/mysql/rds_memory.png`). That's tight but stable, and a reminder of how small a t3.micro is.

## Learning notes – STEP I

**What surprised me.** The cost of a write in MySQL comes from round trips, not from the SQL. My add-item transaction is two trivial indexed statements, and it was still the slowest operation, because BEGIN/UPDATE/INSERT/COMMIT is four network trips plus a durable commit. Also, "rows affected" means *changed*, not *matched*, by default. That one could have produced intermittent false 404s that I'd never have reproduced on purpose.

**Database concepts that were new to me.** Clustered indexes (the PK *is* the table layout in InnoDB, which is why I picked the composite PK), lock ordering as a deadlock-prevention technique, and how database/sql's pool lazily re-prepares statements on each connection.

**Implementation journey.** The first attempt didn't fail on SQL. It failed on startup ordering: the app connected before MySQL was listening. Designing for that up front (serve 503 until ready) meant the RDS deploy worked the first time. To optimize for the 150-op test I prepared statements once, made GET a single JOIN, and ran the test from inside the VPC so I was measuring the database and not my Wi-Fi.

**What I'd do differently.** Expose `db.Stats()` (open/in-use/idle/wait count) on an endpoint before deploying. RDS's DatabaseConnections metric is one point per minute and only shows the server side. I'd also run the test three times and report the spread: one 57 ms add_items (the second add of the run) drives most of MySQL's P99, and with one run I can't tell whether that's normal.

# STEP II: DynamoDB

## Partition key strategy

The table is `hw08-shopping-carts`: **partition key `shopping_cart_id` (Number), no sort key, one item per cart**, with items embedded as a map `{"<product_id>": quantity}`. On-demand billing, no GSI, TTL on `expires_at` (30 days) so abandoned carts clean themselves up for free.

- **Why cart id.** Every API call addresses exactly one cart by id, and cart ids have huge cardinality with each cart used by one shopper at a time. So load spreads evenly across partitions and there's no hot key under normal shopping.
- **Ids are random int32s written with `attribute_not_exists`.** MySQL had AUTO_INCREMENT, and DynamoDB has nothing like it. The textbook workaround, a counter item, sends *every* create to the same key, which is a hot partition by design. A random id plus a conditional put spreads creates evenly, and a collision comes back as ConditionalCheckFailed and gets retried with a new id. (CloudWatch logged exactly one ConditionalCheckFailed during the session. That was my smoke test's deliberate add to a missing cart, which correctly returned 404.)
- **Why embedded items and no sort key.** GET becomes one `GetItem` and add becomes one `UpdateItem` with `SET items.#pid = if_not_exists(items.#pid, :zero) + :q`, applied atomically by DynamoDB. Separate item records (PK=cart, SK=product) would turn GET into a Query and buy nothing at this size. A 50-item cart is about 1.7 KB of JSON (`big_cart_check.json`), far under the 400 KB item limit.
- **Which operation per endpoint:** create → `PutItem` (conditional), get → `GetItem`, add → `UpdateItem` (with `attribute_exists` so a missing cart gives 404 instead of a half-made new cart). No Scans anywhere.

**Did it work as expected? Design evolution.** I didn't try a different partition key and then change it. I chose it on paper before writing code, and I want to be honest about that. The one I rejected was `customer_id` as the partition key with the cart as a sort key. A heavy customer would concentrate on one partition, and "get cart by id" would need a GSI. I validated the choice with CloudWatch: **0 throttled requests and 0 throttle events** across ~9,200 DynamoDB calls (CloudWatch request counts: 4,212 GetItem, 1,351 PutItem, 3,653 UpdateItem), and server-side latency averaged 1.0–1.4 ms for GetItem and 2.4–3.6 ms for writes (Figure 6). My load is far too small to *prove* there's no hot partition, though. DynamoDB doesn't expose per-partition metrics without Contributor Insights, which is paid, so I left it off.

## Key differences from the MySQL implementation

| | MySQL | DynamoDB |
|---|---|---|
| Data model | 2 normalized tables, joined on read | 1 item per cart, "pre-joined" at write time |
| Add item | transaction: UPDATE + INSERT…ON DUPLICATE KEY | one UpdateItem expression |
| Ids | AUTO_INCREMENT | random int32 + conditional put |
| Missing cart on add | UPDATE matched 0 rows | ConditionalCheckFailed |
| Ad-hoc questions | any SQL | only what the keys allow (customer history would need a GSI) |
| Connection handling | pool to size and tune | stateless HTTPS calls, SDK retries with backoff |
| Schema changes | migration file on startup | none; attributes are just there |
| Provision time | 5m38s | 16 s |
| Go code | 269 non-blank lines | 269 non-blank lines |

The code size came out identical, which I didn't expect. Where the effort went was different, though. On MySQL it was the pool, startup ordering, the transaction and the schema file. On DynamoDB it was the attribute-value format (numbers travel as strings like `{"N":"42"}`, and map keys must be strings, so product 7 is stored under `"7"`), id generation, and mapping SDK errors to status codes. ConditionalCheckFailed → 404. Throttling/5xx are retried by the SDK (5 attempts, backoff capped at 1 s); if they still fail → 503. ResourceNotFound → 503 plus a log line.

## Eventual consistency observations

GET uses eventually consistent reads by default (half the read cost; CloudWatch shows 26 RCU for the 52 GetItems in the load-test minute, i.e. 0.5 RCU per read). A request header switches it to `ConsistentRead=true`. `tests/consistency_test.py` ran three scenarios, each in both modes: create→GET, add→GET, and 10 concurrent writers plus a polling reader on one cart. When the standard run (100 iterations) showed nothing, I ran a 5× extended probe (500 iterations, 30 concurrent rounds).

**Result: 0 stale reads out of 1,240 eventually consistent reads issued immediately after a write, and 0 backwards reads out of 800 reads polled during concurrent writes.** Strong reads and MySQL also showed 0, and no run lost an update (`consistency_results.json`). Because nothing was ever stale, there's no "time until consistent" to report. Every first read already had the write.

I expected to see at least a few. My best explanation: DynamoDB acknowledges a write once 2 of 3 replicas have it, so a stale read needs to hit the third replica *and* catch it before it catches up. My next read only starts after the write's full HTTP response has returned to the client, which is a few milliseconds later. In-region replication evidently finishes faster than that almost every time. That doesn't mean it can't happen; it means a user clicking "add" and then seeing the cart would almost never notice. (DynamoDB Local could never show it at all, since it's a single node.)

## SQL vs NoSQL trade-offs I ran into

- DynamoDB made me decide my queries **before** my data model. MySQL let me design the data first and query it however I like later. That's why MySQL supports customer history for free, while DynamoDB would need a GSI (and on-demand billing would roughly double write cost for it).
- DynamoDB's single-item atomic update replaced a whole MySQL transaction. That's both simpler code *and* fewer round trips, and it shows up directly in add_items latency (below).
- MySQL has to be sized (instance class, `max_connections`, pool limits). DynamoDB on-demand had nothing to size. It also has nothing to tune when it misbehaves.

![Figure 6 – DynamoDB SuccessfulRequestLatency (server side) by operation, average and max per minute.](../screenshots/dynamodb/ddb_latency.png)

![Figure 7 – DynamoDB consumed read/write capacity units per minute.](../screenshots/dynamodb/ddb_consumed_capacity.png)

![Figure 8 – DynamoDB throttled requests and throttle events: no datapoints at all, i.e. zero.](../screenshots/dynamodb/ddb_throttles.png)

![Figure 9 – DynamoDB UserErrors / SystemErrors / ConditionalCheckFailed. The single ConditionalCheckFailed is my deliberate 404 test.](../screenshots/dynamodb/ddb_errors.png)

![Figure 10 – ECS service CPU/memory during the DynamoDB runs. The 92.8% max is the 7,190-request extended probe on a 0.25 vCPU task.](../screenshots/dynamodb/ecs_cpu_memory.png)

## Learning notes – STEP II

**What surprised me.** (1) I couldn't catch eventual consistency in ~2,000 tries. (2) Server-side latency was ~1–3 ms, yet the client saw ~3–5 ms, so a lot of the time is my service, the SDK signing the request, and the network hop. (3) DynamoDB has no auto-increment, and the obvious fix (a counter item) is exactly the hot-partition anti-pattern the assignment warns about.

**NoSQL concepts that differed from my expectations.** I expected "NoSQL = no transactions, so concurrent adds will lose updates". In fact UpdateItem expressions are atomic, and 2,400 concurrent adds (across both DynamoDB runs) lost nothing. I also expected the attribute-value format to be a bigger deal. It's verbose, but it's really just "everything is tagged with a type and numbers are strings".

**Design evolution and validation.** The design didn't change after testing. I picked cart-id-only and embedded items on paper, and I rejected customer_id as the partition key and a counter-based id before writing code. I validated with CloudWatch (0 throttles, flat 1–4 ms averages through a 92%-CPU burst on my side) and the concurrency test (0 lost updates). I didn't see hot partitions, but my load was nowhere near large enough to cause one, so I can't claim I tested for them.

# STEP III: Comparison

## Data verification

![Figure 11 – `analysis/verify.py` output: both files have 150 operations (50/50/50) with identical schemas; combined_results.json has 300 records with a `database` field.](../screenshots/verification.png)

## Performance comparison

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

![Figure 12 – Response time distribution per database, overall and per operation (log scale).](../screenshots/analysis/latency_boxplot.png)

![Figure 13 – Average per operation (bars) with P95 (ticks).](../screenshots/analysis/per_operation_avg.png)

![Figure 14 – Every request in order. Both runs start with a slow first request; MySQL's add_items band sits visibly above everything else.](../screenshots/analysis/latency_over_time.png)

**How I read this.** It's a split decision, and the split follows the operation, not the database:

- **Single-statement reads and inserts: MySQL is a bit faster.** MySQL's median is 0.76 ms lower, and GET is 0.48 ms faster on average. That's a persistent binary connection to a database 1 hop away, vs a signed HTTPS call to the DynamoDB endpoint.
- **The read-modify-write: DynamoDB is much faster.** add_items is 3.58 ms (42%) faster, because one UpdateItem replaces a 4-round-trip transaction. That's also where most of the P95/P99 gap comes from.
- **Tails: DynamoDB is tighter.** Its P99 is 8.53 ms vs 18.03 ms. MySQL's tail is driven by a few slow writes, including one 56.95 ms add_items.
- **The create_cart gap is mostly one request.** DynamoDB's first create took **95.48 ms**. Excluding each run's first request, create_cart averages 3.96 ms (MySQL) vs 4.60 ms (DynamoDB). The in-memory backend's first request was 99.91 ms too, so most of that is a cold connection from a freshly started runner, not the database. DynamoDB's first call also fetches task credentials and opens TLS. Without first requests, the overall averages are 5.01 ms vs 4.18 ms (`analysis/tables.md`), so DynamoDB's average lead grows a little and nothing else changes.

Both are ~10× under the 50 ms cart-retrieval requirement. At this scale, the honest headline is "both are fast; DynamoDB is more predictable on writes, MySQL slightly quicker on simple reads".

## Consistency model impact

- **How often did I see delays?** Never: 0/1,240 immediate eventually consistent reads were stale, and 0/800 reads during concurrent writes went backwards. MySQL is read-your-writes by construction (one primary, no replicas), and it also showed 0.
- **Which patterns are most exposed?** Read-after-write by the *same user*: add an item, then render the cart. Also anything that reads a value and acts on it, like checkout totals, inventory and "is this cart empty". Concurrent increments are *not* exposed. Both MySQL's upsert and DynamoDB's UpdateItem do the arithmetic server-side, and 0 updates were lost.
- **ACID vs eventual.** MySQL gave me a multi-statement transaction across two tables. DynamoDB gave me single-item atomicity, which is all a cart needs because a cart *is* a single item in my design. If I had to update a cart and an inventory record together, MySQL's transaction is the natural fit. DynamoDB has TransactWriteItems for that, but it costs double and is limited to 100 items.
- **Designing for it.** Use eventual reads for browsing the cart (cheap, and stale for at most a few ms). Use `ConsistentRead=true` at checkout, which my API already supports per request. Return the updated cart from the write itself (UpdateItem `ReturnValues=ALL_NEW`) so the client never needs a follow-up read. Make writes idempotent so a retry after a timeout doesn't double-add.

## Resource efficiency and scaling

| | MySQL (RDS db.t3.micro) | DynamoDB (on-demand) |
|---|---|---|
| Connections | 1 (sequential) → 10 (10 writers); hard cap ~60–90 on this instance, 20 per task in my pool | none to manage |
| Server CPU during tests | 4.3–7.0% | not visible/not mine |
| Server latency (CloudWatch) | read/write ≤ ~2.2 ms | GetItem 1.0–1.4 ms, writes 2.4–3.6 ms avg |
| Throttling / errors | n/a | 0 throttles, 0 system errors, 0 user errors |
| What it consumed | an always-on instance + 20 GB | 3,166 RCU + 5,005 WCU for the whole session (CloudWatch sums) |
| Time to provision | 5m38s | 16 s |
| Idle cost | instance-hours whether used or not | storage only |

**Rough cost of my session** (my estimate from approximate us-east-1 list prices, not a bill): DynamoDB at ~$0.625/M write units and ~$0.125/M read units comes to about $0.003 for 5,005 WCU + 3,166 RCU. RDS at ~$0.017/h for ~22 minutes is about $0.006. Both are tiny. What matters is the shape: RDS bills ~$12/month even at zero traffic, while DynamoDB on-demand bills almost nothing at zero traffic and grows linearly with requests.

**Scaling and predictability.** MySQL's resource use is *predictable but bounded*. More load means more connections (the pool grew 1 → 10 the moment I added concurrency) and more CPU and IOPS on one box, until I resize it, add read replicas or shard. Capacity planning means picking an instance class and a connection budget ahead of time: 20 per task × N tasks must stay under `max_connections`. With my settings, a t3.micro supports only 3–4 tasks. DynamoDB's per-request latency stayed flat while request volume went from 52/min to 2,292/min of GetItem (Figure 6/7). There's nothing to plan except cost. Its catch: on-demand can still throttle if traffic jumps past about double the previous peak instantly, so for a known spike you pre-warm or switch to provisioned capacity. In my runs, the first thing to saturate was neither database. It was **my 0.25 vCPU app task, at 92.8% CPU**.

**Operational complexity I actually experienced.** MySQL: private subnets, a subnet group, a security group chain, an SSM-stored password, a 5½-minute create, startup ordering, pool tuning and a schema file. DynamoDB: one Terraform resource and a table-name env var. On the other hand, when I want to *look* at my data, MySQL gives me SQL, while DynamoDB gives me GetItem by key or a Scan.

## Real-world scenario recommendations

**Scenario A: Startup MVP (100 users/day, 1 developer, limited budget).** **MySQL.** At 100 users/day both databases are far under budget. My slowest MySQL average (add_items, 8.46 ms) is still ~6× under the 50 ms target, and RDS CPU sat at 4–7%. An MVP's queries change weekly, and MySQL answered customer history with one index, where DynamoDB would need a new GSI and a re-think. db.t3.micro is in the free tier for a year, which removes DynamoDB's idle-cost advantage for this team. The extra MySQL plumbing (pool, schema, startup 503) is a one-time cost and I've already paid it.

**Scenario B: Growing business (10K users/day, 5 developers, feature expansion).** **MySQL for the core, DynamoDB for carts if the cart traffic grows.** 10K users/day is a few requests per second, and my single micro instance handled ~1,900 requests in ~5 s of consistency testing at 7% CPU. "Feature expansion" with 5 developers means new queries, reports and joins, and that's where the relational model paid off in my design (the DynamoDB design only answers the three questions I designed it for). Foreign keys and CHECK constraints also protect data from five people's code, not just one person's.

**Scenario C: High-traffic events (50K normal, 1M spike, revenue-critical).** **DynamoDB for carts.** In my data it had the tighter tail (P95 6.02 vs 8.21 ms, P99 8.53 vs 18.03 ms) and the much cheaper write (add_items 4.88 vs 8.46 ms). Its latency stayed flat while traffic grew ~44× between minutes, with 0 throttles. MySQL's limits showed up even in my small test: connections grew 10× with 10 concurrent clients, and a micro instance caps total connections around 60–90, so a 1M-user spike means pooling layers, a much bigger instance, or sharding, all planned in advance. Caveat: pre-warm DynamoDB or use provisioned capacity before a *known* spike, and scale the app tier, because that's what saturated first for me.

**Scenario D: Global platform (multi-region, 24/7, enterprise).** **DynamoDB (global tables) for carts and sessions, with a relational store kept for orders and payments.** Single-region RDS is one writer. Going multi-region means read replicas with a single write region, or a much more complex setup. DynamoDB global tables are multi-writer across regions. My evidence here is limited: I measured one region only. What I can say from my data: 0 stale reads in-region, a tight latency tail, and zero capacity management. Cross-region replication is still eventual (last writer wins), so cart conflicts across regions are possible. That's acceptable for carts but not for money, which is why orders stay relational.

## My evidence-based recommendation

**Shopping cart winner: DynamoDB.**

- **Response time advantage:** add_items, the operation a shopper repeats most, was **3.58 ms faster (42%)**. The tail was **2.19 ms lower at P95 and 9.50 ms lower at P99**, and the average was 0.34 ms lower. MySQL won P50 by 0.76 ms and GET by 0.48 ms. I'm trading half a millisecond on reads for a much more predictable write path.
- **Implementation complexity:** the same amount of Go (269 lines each). But DynamoDB needed no transaction, no pool, no migrations and no startup-ordering logic, and the infra was one resource that provisioned in 16 s instead of 5m38s.
- **Other factors:** 0 stale reads and 0 lost updates in my tests, so eventual consistency didn't cost me anything for this workload. TTL cleans up abandoned carts for free. And a cart really *is* one document that's always fetched by its id.

**When I'd choose MySQL instead:** when the questions aren't known yet (an MVP, analytics, admin tools); when a write must update several entities atomically (orders + inventory + payments); when the team thinks in SQL and needs to explore data by hand; or when traffic is low and steady, so a free-tier or small instance is cheaper than paying per request. If the cart needed real-time "who else has this in their cart" queries or reporting joins, I'd switch my recommendation.

**Polyglot strategy:**

- **Shopping carts → DynamoDB.** That's this assignment's evidence: key-value access, atomic single-item updates, tight tail, TTL for abandonment.
- **User sessions → DynamoDB with TTL.** Same access pattern as carts (get/put by id, expire automatically), with an even smaller item. Eventual reads are fine.
- **Product catalog → MySQL** (read-heavy, so with a cache in front). Catalogs get filtered, sorted and joined by category, brand and price, which is exactly the flexible querying DynamoDB made me give up.
- **Order history → MySQL.** Orders need multi-table ACID (order + lines + payment + inventory), FKs for integrity, and reporting queries. My one-statement transaction was already the slowest operation at 8.46 ms, and that's a price worth paying for money.

## Learning notes – STEP III

**What surprised me.** Neither database won outright. The winner depended on the *operation*: MySQL for single-statement reads and inserts, DynamoDB for read-modify-write. I also expected eventual consistency to be visible and it never was. And the bottleneck I actually hit was my own 0.25 vCPU task, not either database.

**What failed initially.**
- *Schema designs:* none had to change after testing. I designed the MySQL composite key and the DynamoDB single-item layout before coding, and both met the 50 ms target by ~10×.
- *Performance issues I debugged:* MySQL add_items being 3× slower than GET (round trips in the transaction), and the 95–100 ms first requests, which I traced to cold connections because the in-memory backend had one too.
- *Testing approaches I had to change:* running from my laptop (it would have measured my ISP). I moved to an in-VPC runner task. I also scaled the consistency test up 5× when the first run showed nothing, instead of stopping at "0 out of 100".
- *Configuration problems:* the Learner Lab IAM restriction (LabRole only), DynamoDB Local's startup race crashing my container, a ~1 GB Docker build context (no .dockerignore), and my laptop's disk filling up mid-build, which made Docker's disk read-only. All are in `notes/journey.md`.

**Key insights.**
- *I'd definitely choose MySQL* when correctness spans several entities, or when I don't yet know my queries.
- *I'd definitely choose DynamoDB* when every access is "by this key", the load is spiky or unknown, and a single-item atomic update covers the writes.
- *What I'd tell another student:* (1) run your load test from inside AWS, or you'll benchmark your Wi-Fi; (2) read the CloudWatch metrics *before* destroy, because they lag by a minute or two; (3) count round trips: the cost of a database call is mostly how many times you cross the network, not how clever the SQL is; (4) check for old homework still running in Learner Lab, because "stopped" instances come back each session.
- *How hands-on work changed my understanding:* I used to think of SQL vs NoSQL as "consistency vs scale". After building both, I think of it as "flexible questions vs predictable answers". MySQL let me ask anything, and every write paid for that with transactions and round trips. DynamoDB made me commit to three questions up front, and in return each one was a single call. For a shopping cart, I know my three questions.

# Files

| What | Where |
|---|---|
| Service code (3 backends) | `src/` (`mysql.go`, `dynamo.go`, `memory.go`, `handlers.go`) |
| MySQL schema | `db/mysql/schema.sql` |
| Terraform (network, ecr, logging, ecs, rds, dynamodb) | `terraform/` |
| Load / consistency tests | `tests/load_test.py`, `tests/consistency_test.py` |
| Results | `mysql_test_results.json`, `dynamodb_test_results.json`, `inmemory_test_results.json`, `combined_results.json`, `consistency_results.json` |
| Analysis | `analysis/verify.py`, `analysis/analyze.py`, `analysis/tables.md` |
| CloudWatch raw data / charts | `metrics/{mysql,dynamodb}/`, `screenshots/{mysql,dynamodb}/` |
| Notes | `notes/decisions.md`, `notes/journey.md` |
| AWS run log / teardown proof | `results/aws_timeline.json`, `results/teardown_verification.txt` |
