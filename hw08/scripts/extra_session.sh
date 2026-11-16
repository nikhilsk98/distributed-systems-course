#!/usr/bin/env bash
# The second (and last) AWS session: the extra experiments.
# apply -> MySQL ramp + history -> DynamoDB ramp + history + probe +
# random-id bursts -> counter-id bursts -> pull metrics. Destroy is run
# separately right after (and verified with the CLI), so a failure here
# never leaves things up unnoticed.
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=results/aws_extra
mkdir -p "$OUT"
stamp() { date -u +%Y-%m-%dT%H:%M:%SZ; }
TF="terraform -chdir=terraform"

echo "session start $(stamp)" | tee "$OUT/session_start.txt"
$TF apply -auto-approve -input=false -target=module.ecr -target=module.ecr_runner
scripts/build_push.sh
$TF apply -auto-approve -input=false -var db_backend=mysql -var id_mode=random
echo "apply done $(stamp)"
$TF output -json > "$OUT/terraform_outputs.json"

# MySQL
scripts/aws_run.py wait-backend mysql
scripts/aws_run.py exp ext-mysql-ramp "$OUT/ramp_mysql.json" ramp_test.py --label mysql --pool-variants 10,40
scripts/aws_run.py exp ext-mysql-history "$OUT/history_mysql.json" history_test.py --label mysql

# DynamoDB, random ids (final design)
$TF apply -auto-approve -input=false -var db_backend=dynamodb -var id_mode=random
scripts/aws_run.py wait-backend dynamodb:random
scripts/aws_run.py exp ext-dynamodb-ramp "$OUT/ramp_dynamodb.json" ramp_test.py --label dynamodb
scripts/aws_run.py exp ext-dynamodb-history "$OUT/history_dynamodb.json" history_test.py --label dynamodb
scripts/aws_run.py exp ext-dynamodb-probe "$OUT/probe_dynamodb.json" probe_test.py --iterations 3000
scripts/aws_run.py exp ext-dynamodb-burst-random "$OUT/burst_random_1.json" create_burst.py --label random-1
scripts/aws_run.py exp ext-dynamodb-burst-random "$OUT/burst_random_2.json" create_burst.py --label random-2

# DynamoDB, counter ids (the rejected design, measured)
$TF apply -auto-approve -input=false -var db_backend=dynamodb -var id_mode=counter
scripts/aws_run.py wait-backend dynamodb:counter
scripts/aws_run.py exp ext-dynamodb-burst-counter "$OUT/burst_counter_1.json" create_burst.py --label counter-1
scripts/aws_run.py exp ext-dynamodb-burst-counter "$OUT/burst_counter_2.json" create_burst.py --label counter-2
echo "experiments done $(stamp)" | tee "$OUT/experiments_done.txt"

# API container log (pool resize lines, any errors)
GROUP=$($TF output -raw log_group_name)
aws logs filter-log-events --log-group-name "$GROUP" --log-stream-name-prefix api \
  --query 'events[].message' --output text | tr '\t' '\n' > "$OUT/api_container_logs.txt" || true

# CloudWatch datapoints arrive a few minutes late.
sleep 240
scripts/pull_metrics.py mysql ext-mysql metrics/extra/mysql
scripts/pull_metrics.py dynamodb ext-dynamodb metrics/extra/dynamodb
echo "metrics pulled $(stamp)" | tee "$OUT/metrics_pulled.txt"
