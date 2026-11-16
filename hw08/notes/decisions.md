# Design decisions

Each one is short on purpose. These are the things I expect to get asked about.

## API

**GET /shopping-carts/{id} response shape.** The HW5 OpenAPI spec only defines create (201 with `shopping_cart_id`) and add-items (204). It has no GET, so I defined one: `{shopping_cart_id, customer_id, items:[{product_id, quantity}], created_at, updated_at}`, with items sorted by product_id. All three backends return byte-for-byte the same shape, so the load test can't tell them apart except by speed.

**Add item = add to the quantity, not overwrite.** The spec describes `quantity` as "number of items to add", so adding product 7 twice with 2 and 3 gives 5. That makes add-item an upsert on (cart, product), and it's the reason for the UNIQUE(cart_id, product_id) key in MySQL and the map-entry update in DynamoDB.

**No product existence check.** The spec allows a 404 for "cart or product not found", but the product catalog belongs to the product service from HW5 (in memory, one seeded product). I validate product_id as a positive int32 and don't do a cross-service lookup or a cross-service foreign key. If I wanted that check, it should be a call to the product service, not a FK into another service's table.

**Status codes.** 201 create, 200 get, 204 add, 400 for bad JSON / missing fields / non-positive ids / quantity outside 1..10000, 404 for a missing cart, 503 when the DB can't be reached (connection refused, timeout, throttled after retries, schema not applied yet), and 500 for anything else. I cap quantity at 10,000 per request so repeated adds can't realistically overflow an INT.

**One image, `DB_BACKEND=memory|mysql|dynamodb`.** One ECS service, one task definition. Switching backends is `terraform apply -var db_backend=...`, which creates a new task definition revision. RDS and the DynamoDB table stay up the whole time, so every backend is tested on the same task size, subnets and network path.

**Per-request DB deadline of 3 s.** Every handler wraps its DB call in a 3-second context. A hung database becomes a 503 quickly instead of piling up goroutines and connections.

## MySQL (STEP I)

**Two tables, no customers table.** `carts(cart_id, customer_id, created_at, updated_at)` and `cart_items(cart_id, product_id, quantity, added_at, updated_at)`. customer_id comes from an identity system we don't own, and no endpoint reads customer fields. A customers table would just be a FK target with nothing in it. If we owned customers I'd add it and a FK from carts.

**Composite primary key (cart_id, product_id) on cart_items.** This *is* the UNIQUE(cart_id, product_id) constraint. I made it the primary key instead of a surrogate `item_id` plus a separate unique index. InnoDB clusters rows by primary key, so all items of one cart are stored next to each other and "items by cart" is one range scan of the clustered index. A surrogate id would mean a secondary-index lookup and then a hop back to the clustered index for every item. It also means one fewer index to maintain on every insert.

**Indexes.** Cart by id = `carts` PK. Items by cart = prefix of the `cart_items` PK, which also covers the FK, so InnoDB doesn't add its own index. Carts by customer = `idx_carts_customer_created (customer_id, created_at)`. The created_at part lets "customer's carts, newest first" read the index in order with no filesort. I didn't add anything else, since every extra index slows down every insert.

**FK with ON DELETE CASCADE.** cart_items.cart_id references carts.cart_id. Deleting a cart (cleanup of abandoned carts) removes its items in the same statement, so orphaned items can't exist. CHECK constraints (quantity > 0, ids > 0) back up the API validation at the DB level. MySQL 8.0.16+ actually enforces them.

**Signed INT AUTO_INCREMENT for cart_id.** The API says shopping_cart_id is int32, and signed INT tops out at exactly 2^31-1, so the DB can never hand out an id the API can't represent. BIGINT would be the choice if the API allowed int64.

**DATETIME(6) timestamps.** Microsecond precision. It also matters for correctness: see `clientFoundRows` below.

**Add-item transaction.** One transaction, two statements, always in the same order:
1. `UPDATE carts SET updated_at = NOW(6) WHERE cart_id = ?`. 0 rows → 404. This also takes the cart row's exclusive lock.
2. `INSERT ... ON DUPLICATE KEY UPDATE quantity = cart_items.quantity + new.quantity`.

Locking the parent row first serializes concurrent writers to the same cart and gives a fixed lock order (cart, then item), so two writers can't deadlock. Writers to different carts don't block each other because InnoDB locks rows, not tables. The upsert does the arithmetic inside MySQL, so there's no read-modify-write in Go and no lost updates. The concurrency test confirmed 0 lost updates over 20 rounds of 10 parallel writers. I used the `AS new` alias instead of `VALUES()` because `VALUES()` in ON DUPLICATE KEY UPDATE is deprecated since 8.0.20.

**Create cart isn't a transaction.** It's one INSERT into one table, which is already atomic.

**GET is one LEFT JOIN.** `carts LEFT JOIN cart_items ... WHERE c.cart_id = ? ORDER BY product_id`. LEFT, not INNER, so an empty cart still returns a row (with NULL item columns) instead of looking like a 404. One round trip no matter how many items, so no N+1.

**Connection pool.**
- `MaxOpenConns = 20`. db.t3.micro has 1 GiB of RAM, and RDS's default `max_connections` formula gives it roughly 60–90. Two tasks × 20 = 40 stays under that and leaves room for my admin client and RDS's internal connections. More connections than the 2 vCPUs can use would only add contention.
- `MaxIdleConns = 10`. Keeps half the pool warm, so a burst doesn't pay TCP + auth on every request, but a quiet task doesn't sit on 20 connections.
- `ConnMaxLifetime = 5m`. Well under MySQL's `wait_timeout` (8 h), so we never use a connection the server already killed. It also means a failover or DNS change is picked up within 5 minutes.
- `ConnMaxIdleTime = 1m`. Idle extras get closed quickly.
- Driver timeouts: dial 3 s, read 5 s, write 5 s. A dead DB fails fast.

**Prepared statements, prepared once.** The `go-sql-driver/mysql` default (`interpolateParams=false`) sends real server-side prepared statements. If you just call `db.Exec(query, args...)`, each call is prepare + execute + close = 3 round trips. I `Prepare` the four hot statements once at startup. database/sql re-prepares them lazily per pooled connection, so after warm-up each call is 1 round trip. Parameters never get spliced into SQL text, which is the SQL-injection defense.

**`clientFoundRows=true`.** MySQL's "rows affected" for an UPDATE normally counts rows *changed*. Two adds to the same cart within the same timestamp tick would change nothing, report 0, and my code would return a false 404. With clientFoundRows it reports rows *matched*. DATETIME(6) makes the collision unlikely anyway, but this makes it impossible.

**Schema applied by the service at startup.** `db/mysql/schema.sql` is copied into the image and run statement by statement on boot. Everything is `CREATE TABLE IF NOT EXISTS`, so restarts and multiple tasks are harmless. The HTTP server starts first and answers 503 until the schema is in, so the task doesn't crash-loop while RDS is still booting. For a real project I'd move to versioned migrations (golang-migrate) since IF NOT EXISTS can't alter a table.

**Master user for the app.** The app connects as the RDS master user. A separate least-privilege MySQL user (SELECT/INSERT/UPDATE on `carts.*` only) is the right thing in production. I skipped it because creating that user needs a bootstrap step that runs as master anyway, and this database only lives for one test session.

## DynamoDB (STEP II)

**Partition key = `shopping_cart_id` (Number), no sort key.** Every access pattern in the API is "by cart id". A cart id is high-cardinality, and each cart is touched by one shopper at a time, so requests spread evenly across partitions. DynamoDB hashes the key, so even sequential ids would spread. A sort key would only help if I stored several items per cart (see next point).

**Single table, items embedded as a map.** One DynamoDB item per cart: `items` is a map from product_id (as a string) to quantity. GET is then one `GetItem` (1 RCU for eventual reads under 4 KB). Add-item is one `UpdateItem` with `SET items.#pid = if_not_exists(items.#pid, :zero) + :q`, which is atomic on the server. The alternative was separate item records (PK=cart_id, SK=product_id) read with a Query. That would cost a Query instead of a GetItem and give no benefit at this size. The 400 KB item limit isn't a concern either: a 50-item cart is about 1–2 KB.

**How it maps to MySQL.** MySQL normalizes into two tables and joins on read. DynamoDB pre-joins at write time by storing the cart as one document. The MySQL design can answer questions I haven't thought of yet; the DynamoDB design answers exactly the three questions the API asks, in one request each.

**Cart ids: random int32 + conditional put.** MySQL has AUTO_INCREMENT, but DynamoDB has no sequence. The usual workaround, an atomic counter item, makes every create hit the same partition key, which is a hot key by design. Instead the service picks a random positive int32 and writes with `attribute_not_exists(shopping_cart_id)`. A collision (rare: ~millions of carts out of 2^31) comes back as ConditionalCheckFailed and we retry with a new id, up to 5 times. Nothing gets silently overwritten. If the API allowed string ids, I'd use UUIDs and skip the retry.

**404 on add to a missing cart.** UpdateItem would normally create the item if it's missing (an upsert). `ConditionExpression attribute_exists(shopping_cart_id)` makes it fail instead, and ConditionalCheckFailed maps to 404, matching MySQL's behaviour.

**No GSI.** None of the three endpoints reads by customer. On on-demand billing, a GSI copies every write into the index, which roughly doubles write cost for a query nobody makes yet. If customer history became a real endpoint, I'd add a GSI on (customer_id, created_at) with KEYS_ONLY projection. This is the one place the DynamoDB design does less than the MySQL one, and I'm OK with that trade.

**Consistency.** GET defaults to eventually consistent reads (half the read cost) and accepts `X-Consistent-Read: true` to force `ConsistentRead=true`. The consistency test uses the header to compare the two modes. For a shopping cart, a read that's a few ms stale is harmless, because the next refresh fixes it, and the writes themselves (UpdateItem) are atomic either way. The place I'd use strong reads is checkout, where the exact cart contents are about to become an order.

**Error handling.** The SDK's standard retryer handles throttling and 5xx with exponential backoff and jitter (5 attempts, backoff capped at 1 s, so it fits in the 3 s request deadline). After that: ConditionalCheckFailed → 404 (or a new id on create), throttling / ProvisionedThroughputExceeded / RequestLimitExceeded / InternalServerError / network errors → 503, ResourceNotFound (table missing) → 503 with a log line. That last one is really a misconfiguration, but from the client's side the service is unavailable either way.

**Attribute-value format.** Numbers go over the wire as strings (`{"N": "42"}`), and map keys must be strings, so product_id 7 is stored under key `"7"`. I wrote the encode/decode by hand (about 40 lines) instead of using `attributevalue.MarshalMap`, so the types are explicit. Maps also have no order, so I sort items by product_id after reading to match MySQL's ORDER BY.

**TTL on `expires_at`.** Carts expire 30 days after creation. TTL deletes are free, and that's the DynamoDB version of an "abandoned cart cleanup" cron job. MySQL would need an event or a job doing `DELETE FROM carts WHERE updated_at < ...`, with the cascade cleaning up the items.

## Testing

**Run the tests from inside the VPC.** From my laptop, every request would include ~20–30 ms of home-internet round trip plus jitter. That's bigger than the DB differences I'm trying to measure. The load and consistency scripts use only the Python standard library, are baked into a tiny runner image, and run as a one-off Fargate task in the same subnets and security group as the API. Results come back through stdout → CloudWatch Logs → `scripts/aws_run.py`. The JSON files contain exactly what the script measured.

**Load test shape.** 50 sessions, run one after another. Each session creates a cart, adds one product to *that* cart, and reads it back. That gives 150 ops (50/50/50), and add/get always target carts from this run. The fixed random seed (6650) means every backend gets the same customer ids, product ids and quantities. Sequential on purpose: with concurrency, client-side queuing would leak into response_time. The concurrency question is covered by the consistency test's 10-writer bursts.

**Success criteria.** create = 201 with an integer shopping_cart_id. add = 204. get = 200 and the body's shopping_cart_id equals the id we asked for. Separately, the script counts gets that didn't contain the item we'd just added ("missing own write"). That's printed in the summary but doesn't count as a failure, so a consistency effect wouldn't be mixed up with an error rate.

## Cost-driven choices

- **No NAT gateway** (~$0.045/h + data). ECS tasks run in the default VPC's public subnets with `assign_public_ip = true`, so they reach ECR, CloudWatch Logs and SSM directly. The task security group only lets in port 8080 from my /32 and from itself (the test runner).
- **RDS in new private subnets** with a route table that has no internet route. The RDS security group allows 3306 only from the ECS task security group. Subnets and route tables are free.
- **No VPC interface endpoints** (billed hourly per AZ). I did add the **DynamoDB gateway endpoint**, which is free.
- **RDS:** db.t3.micro, single-AZ, 20 GB gp3 (the minimum), backup retention 0, no Performance Insights, no enhanced monitoring, no storage autoscaling, skip_final_snapshot, no deletion protection, not publicly accessible.
- **DynamoDB:** PAY_PER_REQUEST, no streams, no PITR, no global tables. TTL is on because it's free and reduces storage. In the second session the table got one GSI (customer history, KEYS_ONLY projection), see below.
- **ECS:** 0.25 vCPU / 0.5 GB, desired_count 1 (the Terraform variable refuses more than 2), no autoscaling, no Container Insights. The deployment settings (min 0% / max 100%) replace the task in place on a backend switch, so I never pay for two tasks at once.
- **No ALB** (~$0.0225/h + LCU). With one task there's nothing to balance. Tests hit the task's private IP from inside the VPC, and smoke tests hit its public IP from my /32.
- **Secrets:** SSM Parameter Store SecureString, standard tier (free). Secrets Manager would be $0.40/secret/month.
- **CloudWatch:** log retention 1 day, no dashboards, no alarms, no custom metrics. Metrics were pulled with `get-metric-data` into local JSON.
- **ECR:** lifecycle policy keeps 1 image, `force_delete = true` so destroy removes the repos.
- **One AWS session.** Apply → test all three backends → pull metrics → destroy. The analysis and the report were done locally afterwards.
- **IAM:** Learner Lab doesn't allow creating roles, so tasks use the pre-made `LabRole` (as in HW5). `terraform/iam.tf` renders the least-privilege policy I'd attach instead: GetItem/PutItem/UpdateItem/DescribeTable on this one table ARN, and ssm:GetParameters on the one password parameter.

## Extra experiments (second AWS session)

After the first report I went back to the spec and found gaps: I'd never pushed past one client at a time, never looked at the pool from the app side, never tested a 50-item cart on AWS, and had nothing to show for the partition key except "it didn't throttle". These are the choices behind the follow-up experiments.

**Concurrency ramp: same work at every level.** `tests/ramp_test.py` runs 200 sessions per level at 10, 25, 50 and 100 concurrent sessions. Only the number of worker threads changes; the total work (200 × 53 calls = 10,600) stays the same, so the levels are directly comparable. A session is create → add product 1 → GET (1 item) → add products 2..50 → GET (50 items). Each worker keeps one keep-alive connection, like a browser tab would. A 20-session warm-up runs first and isn't reported.

**The runner gets 1 vCPU, the API stays at 0.25.** 100 Python threads on 0.25 vCPU would measure the client's own queueing. The runner only exists for a few minutes, so 1 vCPU/2 GB costs almost nothing. The test script records its own CPU time per level to show it wasn't the bottleneck. The API task stays at the smallest size so the numbers line up with the first session.

**Pool stats from inside the app (`GET /debug/pool`).** It returns `db.Stats()` (open, in-use, idle, WaitCount, WaitDuration, closes by reason) plus goroutines and the process's CPU seconds. It never touches the database, so it still answers while the pool is fully checked out. The ramp samples it every 200 ms. For per-level numbers I diff the idle samples right before and right after each level, so the deltas cover the whole level. CPU seconds let me compute the API task's CPU use from the app side at sub-minute resolution, which CloudWatch's 1-minute ECS metric can't.

**Resizing the pool at runtime (`POST /debug/pool`).** To work out *what* limits throughput, I needed the same load at different pool sizes. A redeploy per size costs a minute or two of task replacement, so the endpoint calls `SetMaxOpenConns`/`SetMaxIdleConns` on the live pool instead. The ramp re-runs the 100-session level at pool 10 and pool 40, then sets it back to 20. `GET /debug/mysql-status` reads `max_connections`, `Threads_connected` and `Max_used_connections` from the server before and after, but never during a level, because it needs a pool connection itself.

**The DynamoDB side has a pool too.** The SDK's HTTP client keeps only 10 idle connections per host by default. At 100 concurrent requests the other 90 would be opened and closed each time, with a full TLS handshake on a 0.25 vCPU task. I set `MaxIdleConnsPerHost` to 100 (`DDB_MAX_IDLE_CONNS`) so the comparison is pool against pool. The 150-op test is sequential and only ever used one connection, so this doesn't change it.

**Counting retries the SDK hides.** The standard retryer absorbs throttling with backoff, so a throttle shows up only as a slower request. I wrapped the retryer to count every retry and whether it was a throttle, and `/debug/pool` exposes the counters. Together with CloudWatch's ThrottledRequests and WriteThrottleEvents, that's my throttling evidence. I did *not* turn on Contributor Insights (per-key traffic graphs), because it's billed per rule and per event.

**`ID_MODE=counter|random`.** Counter mode is the AUTO_INCREMENT imitation I'd rejected on paper: `UpdateItem ADD next_id :1` on one item (partition key 0, which can never be a cart id), then the conditional PutItem with the returned number. So every create in the system goes through one key, and each create costs two calls. I built it as a switch rather than a branch so both modes run on the same image and table. `create_burst.py` sends 3,000 creates at 100 concurrent (after 200 warm-up creates), twice per mode. `/health` reports the mode, so the session script can wait for the right task after a redeploy.

**Server-side consistency probe (`POST /debug/consistency-probe`).** The HTTP consistency test always has a few ms between "write acknowledged" and "read sent", because the response travels back to the runner first. The probe runs inside the service: write, then immediately an eventually consistent GetItem (gap measured, microseconds), then re-read with no sleep until the write is visible. It records how many were stale and how long they took to converge. Two kinds: `update` (bump a version on one of 20 rotating items) and `insert` (brand-new item, so stale = not found). Each runs in both read modes. Probe items use negative ids, so they can't collide with carts or the counter, and they have a 1-hour TTL.

**Customer history (`GET /customers/{id}/shopping-carts`).**
- *MySQL:* `ORDER BY created_at DESC, cart_id DESC LIMIT ?` on the existing `(customer_id, created_at)` index. InnoDB secondary indexes carry the primary key, so this is an index-only backward range scan.
- *DynamoDB:* a GSI `customer_created_idx` (hash `customer_id`, range `created_at`) with a **KEYS_ONLY** projection. Every entry is just customer, timestamp and cart id, so the extra write per create is tiny and the items map is never copied into the index. The endpoint only returns those three fields on both backends, so the GSI never has to fetch from the base table.
- *Timestamps:* I switched DynamoDB's timestamps to a fixed-width format (`...05.120000Z`). RFC3339Nano trims trailing zeros, and that breaks string order inside the index (".1Z" sorts after ".12Z").
- *Visibility test:* GSIs are only eventually consistent, so `history_test.py` creates a cart and lists that customer immediately, 300 times, and counts how often the new cart is missing.

**Debug endpoints are opt-in.** `DEBUG_ENDPOINTS=true` registers them; off by default. On AWS the API's security group only admits the runner task and my /32, so nobody else could resize the pool or start a probe.

**Cost of the extras.** The same cost-minimized stack as the first session, applied once and destroyed right after. The extras were a 1 vCPU runner for a few minutes at a time, about 113k DynamoDB requests (CloudWatch request counts over the experiment window: 59,400 UpdateItem, 26,411 GetItem, 25,981 PutItem, 1,107 Query), one GSI on an on-demand table (pay per write, nothing while idle), and RDS for about 55 minutes. About 25 of those minutes were wasted while the lab credentials were expired (journey §12). My rough estimate from list prices is well under $0.10 for the whole second session.

**What the results changed in the design.**
- *Keep random ids.* Counter ids cost 44% of create throughput and about 100 ms at P50 under the same load, with no throttling, so the hot key wasn't the problem at this rate. The second call on the CPU-bound task was.
- *Set MaxIdleConns equal to MaxOpenConns under sustained load.* With 10 idle against 20 open, the pool closed and reopened 420 connections during the ramp (Connections went 27 → 447).
- *Strong reads (or ReturnValues=ALL_NEW) for "add, then show the cart".* Stale reads did show up under load and in the in-service probe.
- *Customer history is MySQL's job, if it matters right after a create.* The GSI missed a just-created cart 22.7% of the time.
