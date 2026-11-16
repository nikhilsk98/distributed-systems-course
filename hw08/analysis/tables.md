Data source: `combined_results.json` (300 records: 150 MySQL + 150 DynamoDB)

| Metric | MySQL | DynamoDB | Winner | Margin |
|---|---|---|---|---|
| Avg Response Time (ms) | 5.14 | 4.79 | DynamoDB | 0.34 ms (6.7% lower) |
| P50 Response Time (ms) | 3.68 | 4.45 | MySQL (RDS) | 0.76 ms (17.2% lower) |
| P95 Response Time (ms) | 8.21 | 6.02 | DynamoDB | 2.19 ms (26.7% lower) |
| P99 Response Time (ms) | 18.03 | 8.53 | DynamoDB | 9.50 ms (52.7% lower) |
| Success Rate (%) | 100.0 | 100.0 | Tie | 0 |
| Total Operations | 150 | 150 |  |  |

| Operation | MySQL Avg (ms) | DynamoDB Avg (ms) | Faster By |
|---|---|---|---|
| CREATE_CART | 4.35 | 6.42 | MySQL by 2.07 ms (32.2%) |
| ADD_ITEMS | 8.46 | 4.88 | DynamoDB by 3.58 ms (42.3%) |
| GET_CART | 2.60 | 3.08 | MySQL by 0.48 ms (15.6%) |

| Operation | Database | Avg | P50 | P95 | P99 | Min | Max | Success % |
|---|---|---|---|---|---|---|---|---|
| CREATE_CART | MySQL (RDS) | 4.35 | 3.68 | 6.31 | 17.56 | 3.40 | 23.45 | 100 |
| CREATE_CART | DynamoDB | 6.42 | 4.46 | 6.22 | 51.97 | 4.00 | 95.48 | 100 |
| ADD_ITEMS | MySQL (RDS) | 8.46 | 7.20 | 9.86 | 35.12 | 6.85 | 56.95 | 100 |
| ADD_ITEMS | DynamoDB | 4.88 | 4.64 | 6.12 | 8.53 | 4.24 | 9.64 | 100 |
| GET_CART | MySQL (RDS) | 2.60 | 2.56 | 2.89 | 3.23 | 2.39 | 3.44 | 100 |
| GET_CART | DynamoDB | 3.08 | 2.78 | 5.39 | 6.47 | 2.25 | 6.82 | 100 |

Sensitivity: overall stats without each run's first request (149 ops each)

| Database | Avg | P50 | P95 | P99 | Max |
|---|---|---|---|---|---|
| MySQL (RDS) | 5.01 | 3.68 | 8.05 | 11.93 | 56.95 |
| DynamoDB | 4.18 | 4.45 | 5.91 | 7.10 | 9.64 |

Bootstrap 95% CI for mean difference, MySQL minus DynamoDB (10,000 resamples, seed 6650; positive = MySQL slower)

| Scope | Mean difference (ms) | 95% CI (ms) | CI contains 0? |
|---|---|---|---|
| All 150 ops | +0.34 | [-1.26, +1.63] | yes |
| CREATE_CART | -2.07 | [-6.17, +0.42] | yes |
| ADD_ITEMS | +3.58 | [+2.32, +5.75] | no |
| GET_CART | -0.48 | [-0.76, -0.24] | no |
