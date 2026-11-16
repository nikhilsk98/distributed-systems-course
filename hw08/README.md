# HW8: Shopping carts on MySQL (RDS) and DynamoDB

One Go service, three storage backends picked by `DB_BACKEND=memory|mysql|dynamodb`.
The full write-up is in [`report/report.md`](report/report.md) ([PDF](report/report.pdf)).
Design reasoning is in [`notes/decisions.md`](notes/decisions.md), and what went wrong is in [`notes/journey.md`](notes/journey.md).

## Run locally (free)

```bash
docker compose up -d --build          # MySQL 8.0, DynamoDB Local, and the app on 3 ports
scripts/smoke_test.sh http://localhost:8081   # mysql
scripts/smoke_test.sh http://localhost:8082   # dynamodb (local)
scripts/smoke_test.sh http://localhost:8083   # memory
python3 tests/load_test.py http://localhost:8081 out.json
python3 tests/consistency_test.py http://localhost:8082 out.json --label dynamodb
docker compose down
```

## Run on AWS (one short session)

```bash
echo 'admin_cidrs = ["<your-ip>/32"]' > terraform/terraform.tfvars
terraform -chdir=terraform init
terraform -chdir=terraform apply -target=module.ecr -target=module.ecr_runner
scripts/build_push.sh
terraform -chdir=terraform apply                       # RDS takes ~6 min
scripts/aws_run.py wait-backend mysql
scripts/aws_run.py load mysql_test_results.json mysql
scripts/aws_run.py consistency results/aws/consistency_mysql.json mysql
terraform -chdir=terraform apply -var db_backend=dynamodb
scripts/aws_run.py wait-backend dynamodb
scripts/aws_run.py load dynamodb_test_results.json dynamodb
scripts/aws_run.py consistency results/aws/consistency_dynamodb.json dynamodb
scripts/pull_metrics.py mysql && scripts/pull_metrics.py dynamodb
terraform -chdir=terraform destroy
```

## Analysis (local, after destroy)

```bash
python3 -m venv .venv && .venv/bin/pip install matplotlib markdown
.venv/bin/python analysis/verify.py            # -> combined_results.json, screenshots/verification.png
.venv/bin/python analysis/analyze.py           # -> analysis/tables.md, screenshots/analysis/*.png
.venv/bin/python analysis/inmemory_compare.py
python3 analysis/consistency_summary.py        # -> consistency_results.json
.venv/bin/python scripts/plot_metrics.py mysql && .venv/bin/python scripts/plot_metrics.py dynamodb
.venv/bin/python scripts/build_report.py       # -> report/report.pdf
```
