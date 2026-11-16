# Extra experiments: tables

Source: `results/aws_extra/`.

## Concurrency ramp (200 sessions x 53 calls per level)

| DB | Sessions | Calls/s | HTTP errors | Stale GETs | create P50/P99 | add P50/P99 | GET 1-item P50/P99 | GET 50-item P50/P99 | API CPU |
|---|---|---|---|---|---|---|---|---|---|
| MySQL (RDS) | 10 | 671 | 0 | 0/400 | 4.69 / 55.67 | 8.41 / 61.03 | 2.47 / 52.54 | 2.65 / 53.78 | 24% |
| MySQL (RDS) | 25 | 717 | 0 | 0/400 | 8.32 / 83.37 | 12.66 / 92.39 | 3.88 / 79.81 | 4.12 / 78.51 | 24% |
| MySQL (RDS) | 50 | 824 | 0 | 0/400 | 15.77 / 108.90 | 80.14 / 177.40 | 11.91 / 173.96 | 11.03 / 110.39 | 25% |
| MySQL (RDS) | 100 | 816 | 0 | 0/400 | 43.46 / 353.12 | 97.98 / 410.04 | 90.21 / 392.11 | 78.00 / 289.46 | 24% |
| MySQL (RDS) | 100 (pool 10) | 674 | 0 | 0/400 | 86.31 / 395.12 | 101.68 / 635.02 | 93.36 / 476.64 | 74.17 / 507.46 | 24% |
| MySQL (RDS) | 100 (pool 40) | 898 | 0 | 0/400 | 86.58 / 216.50 | 100.29 / 285.72 | 87.11 / 187.98 | 15.84 / 192.49 | 25% |
| DynamoDB | 10 | 446 | 0 | 1/400 | 5.81 / 86.81 | 5.70 / 86.67 | 3.68 / 84.89 | 3.50 / 83.95 | 25% |
| DynamoDB | 25 | 522 | 0 | 2/400 | 56.45 / 104.12 | 13.24 / 102.34 | 6.40 / 94.45 | 6.07 / 96.84 | 25% |
| DynamoDB | 50 | 549 | 0 | 0/400 | 96.14 / 203.42 | 96.18 / 200.25 | 95.95 / 296.99 | 84.93 / 191.72 | 25% |
| DynamoDB | 100 | 549 | 0 | 5/400 | 115.00 / 400.46 | 190.31 / 388.84 | 188.43 / 381.17 | 105.98 / 320.07 | 25% |

## MySQL pool during the ramp (from /debug/pool, 200 ms samples)

| Phase | MaxOpen | in-use max | in-use mean | samples at cap | waits | waits per call | avg wait per waiter (ms) | closed by MaxIdle |
|---|---|---|---|---|---|---|---|---|
| c10 | 20 | 10 | 7.6 | 0/78 | 0 | 0.0 | 0.0 | 0 |
| c25 | 20 | 20 | 17.32 | 36/72 | 3577 | 0.337 | 5.756 | 378 |
| c50 | 20 | 20 | 19.84 | 61/62 | 10398 | 0.981 | 22.363 | 12 |
| c100 | 20 | 20 | 19.68 | 61/63 | 10467 | 0.987 | 79.666 | 21 |
| c100_pool10 | 10 | 10 | 9.78 | 76/78 | 10548 | 0.995 | 122.137 | 5 |
| c100_pool40 | 40 | 40 | 39.2 | 53/55 | 10257 | 0.968 | 35.123 | 20 |

MySQL server status: {"before": {"Aborted_connects": "4", "Connections": "27", "Innodb_row_lock_time": "0", "Innodb_row_lock_waits": "0", "Max_used_connections": "3", "Threads_connected": "3", "Threads_running": "2", "max_connections": "61"}, "after_ramp": {"Aborted_connects": "4", "Connections": "447", "Innodb_row_lock_time": "0", "Innodb_row_lock_waits": "0", "Max_used_connections": "23", "Threads_connected": "12", "Threads_running": "2", "max_connections": "61"}, "after_pool10": {"Aborted_connects": "4", "Connections": "452", "Innodb_row_lock_time": "0", "Innodb_row_lock_waits": "0", "Max_used_connections": "23", "Threads_connected": "7", "Threads_running": "2", "max_connections": "61"}, "after_pool40": {"Aborted_connects": "4", "Connections": "487", "Innodb_row_lock_time": "0", "Innodb_row_lock_waits": "0", "Max_used_connections": "42", "Threads_connected": "22", "Threads_running": "2", "max_connections": "61"}}

## Partition key experiment (creates only, 100 concurrent)

| Run | Creates/s | Errors | Mean | P50 | P95 | P99 | Max | SDK retries | throttle retries | API CPU | ids contiguous |
|---|---|---|---|---|---|---|---|---|---|---|---|
| random-1 | 566 | 0 | 173.79 | 190.32 | 295.70 | 389.57 | 495.39 | 0 | 0 | 28% | False |
| random-2 | 567 | 0 | 172.69 | 191.73 | 292.80 | 314.33 | 403.94 | 0 | 0 | 26% | False |
| counter-1 | 313 | 0 | 315.44 | 298.38 | 506.16 | 991.94 | 1308.25 | 0 | 0 | 26% | True |
| counter-2 | 326 | 0 | 301.83 | 298.71 | 494.42 | 592.73 | 700.76 | 0 | 0 | 26% | True |

## Server-side consistency probe (DynamoDB)

| Kind | Read mode | Iterations | Stale | Stale rate | Max convergence (ms) | Write P50 (ms) | Read P50 (ms) | Ack->read gap P50 (us) |
|---|---|---|---|---|---|---|---|---|
| update | eventual | 3000 | 3 | 0.100% | 5.75 | 3.82 | 2.36 | 0.3 |
| update | strong | 3000 | 0 | 0.000% | 0.00 | 3.79 | 2.33 | 0.3 |
| insert | eventual | 3000 | 27 | 0.900% | 15.89 | 3.58 | 1.87 | 0.2 |
| insert | strong | 3000 | 0 | 0.000% | 0.00 | 3.65 | 2.32 | 0.3 |

## Customer history (GET /customers/{id}/shopping-carts)

| DB | Call | Mean | P50 | P95 | P99 | Returned |
|---|---|---|---|---|---|---|
| MySQL (RDS) | history_1_carts | 1.70 | 1.69 | 1.83 | 2.00 | 1 |
| MySQL (RDS) | history_10_carts | 1.72 | 1.69 | 1.86 | 2.04 | 10 |
| MySQL (RDS) | history_50_carts | 1.83 | 1.81 | 1.96 | 2.05 | 50 |
| MySQL (RDS) | get_cart_baseline | 1.72 | 1.70 | 1.86 | 1.98 |  |
| DynamoDB | history_1_carts | 3.16 | 3.01 | 3.61 | 4.37 | 1 |
| DynamoDB | history_10_carts | 3.46 | 3.26 | 4.42 | 5.12 | 10 |
| DynamoDB | history_50_carts | 4.36 | 3.88 | 5.77 | 21.62 | 50 |
| DynamoDB | get_cart_baseline | 2.77 | 2.06 | 3.12 | 23.97 |  |

| DB | Read-after-create attempts | Missing on first list | Rate |
|---|---|---|---|
| MySQL (RDS) | 300 | 0 | 0.0% |
| DynamoDB | 300 | 68 | 22.7% |

## CloudWatch (1-minute datapoints over the experiment windows)

**mysql**: ecs_cpu_avg max 99.205 (sum 304.628, 8 pts), ecs_cpu_max max 99.543 (sum 489.394, 8 pts), ecs_mem_avg max 4.069 (sum 16.829, 8 pts), conn_avg max 20.0 (sum 41.0, 11 pts), conn_max max 20.0 (sum 41.0, 11 pts), cpu_avg max 39.274 (sum 128.866, 11 pts), cpu_max max 39.274 (sum 128.866, 11 pts), read_iops max 23.034 (sum 27.286, 11 pts), write_iops max 330.735 (sum 846.933, 11 pts), read_latency max 0.002 (sum 0.005, 11 pts), write_latency max 0.001 (sum 0.007, 11 pts), freeable_memory max 125648896.0 (sum 962007040.0, 11 pts)

**dynamodb**: rcu max 7398.5 (sum 19205.5, 37 pts), wcu max 25444.0 (sum 85381.0, 39 pts), user_errors max None (sum 0, 0 pts), system_errors_getitem max None (sum 0, 0 pts), system_errors_putitem max None (sum 0, 0 pts), system_errors_updateitem max None (sum 0, 0 pts), system_errors_query max None (sum 0, 0 pts), conditional_check_failed max None (sum 0, 0 pts), lat_getitem_avg max 1.662 (sum 11.778, 9 pts), lat_putitem_avg max 4.331 (sum 37.396, 12 pts), lat_updateitem_avg max 3.412 (sum 24.49, 8 pts), lat_query_avg max 1.725 (sum 1.725, 1 pts), lat_getitem_max max 31.518 (sum 157.617, 9 pts), lat_putitem_max max 244.61 (sum 496.245, 12 pts), lat_updateitem_max max 40.022 (sum 235.163, 8 pts), lat_query_max max 5.849 (sum 5.849, 1 pts), count_getitem max 9808.0 (sum 26411.0, 9 pts), count_putitem max 4990.0 (sum 25981.0, 12 pts), count_updateitem max 24904.0 (sum 59400.0, 8 pts), count_query max 1107.0 (sum 1107.0, 1 pts), throttled_getitem max None (sum 0, 0 pts), throttled_putitem max None (sum 0, 0 pts), throttled_updateitem max None (sum 0, 0 pts), throttled_query max None (sum 0, 0 pts), read_throttle_events max None (sum 0, 0 pts), write_throttle_events max None (sum 0, 0 pts), ecs_cpu_avg max 99.205 (sum 472.462, 43 pts), ecs_cpu_max max 99.543 (sum 889.324, 43 pts), ecs_mem_avg max 5.273 (sum 105.642, 43 pts)

