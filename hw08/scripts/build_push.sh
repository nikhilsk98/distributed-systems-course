#!/usr/bin/env bash
# Build the API and test-runner images for linux/amd64 (Fargate) and push
# them to the ECR repos Terraform created.
set -euo pipefail
cd "$(dirname "$0")/.."

API_REPO=$(terraform -chdir=terraform output -raw ecr_repository_url)
RUNNER_REPO=$(terraform -chdir=terraform output -raw ecr_runner_repository_url)
REGISTRY=${API_REPO%%/*}
REGION=${AWS_REGION:-us-east-1}

aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$REGISTRY"

docker buildx build --platform linux/amd64 -f src/Dockerfile -t "$API_REPO:latest" --push .
docker buildx build --platform linux/amd64 -f tests/Dockerfile.runner -t "$RUNNER_REPO:latest" --push .
echo "pushed $API_REPO:latest and $RUNNER_REPO:latest"
