#!/usr/bin/env bash
# Resume the extra session after the Learner Lab credentials expired in the
# middle of it (see notes/journey.md). Picks up at the consistency probe.
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=results/aws_extra
stamp() { date -u +%Y-%m-%dT%H:%M:%SZ; }
TF="terraform -chdir=terraform"
echo "resume start $(stamp)" | tee "$OUT/resume_start.txt"

# The service may have been stopped or replaced while the lab was down;
# re-apply the DynamoDB/random config and wait for a healthy task.
$TF apply -auto-approve -input=false -var db_backend=dynamodb -var id_mode=random
scripts/aws_run.py wait-backend dynamodb:random
scripts/aws_run.py exp ext-dynamodb-probe "$OUT/probe_dynamodb.json" probe_test.py --iterations 3000
scripts/aws_run.py exp ext-dynamodb-burst-random "$OUT/burst_random_1.json" create_burst.py --label random-1
scripts/aws_run.py exp ext-dynamodb-burst-random "$OUT/burst_random_2.json" create_burst.py --label random-2

$TF apply -auto-approve -input=false -var db_backend=dynamodb -var id_mode=counter
scripts/aws_run.py wait-backend dynamodb:counter
scripts/aws_run.py exp ext-dynamodb-burst-counter "$OUT/burst_counter_1.json" create_burst.py --label counter-1
scripts/aws_run.py exp ext-dynamodb-burst-counter "$OUT/burst_counter_2.json" create_burst.py --label counter-2
echo "experiments done $(stamp)" | tee "$OUT/experiments_done.txt"

GROUP=$($TF output -raw log_group_name)
aws logs filter-log-events --log-group-name "$GROUP" --log-stream-name-prefix api \
  --query 'events[].message' --output text | tr '\t' '\n' > "$OUT/api_container_logs.txt" || true

sleep 240
scripts/pull_metrics.py mysql ext-mysql metrics/extra/mysql
scripts/pull_metrics.py dynamodb ext-dynamodb metrics/extra/dynamodb
echo "metrics pulled $(stamp)" | tee "$OUT/metrics_pulled.txt"
