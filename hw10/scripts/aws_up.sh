#!/usr/bin/env bash
# Provision the 6 instances and ship the image to the 5 DB nodes. The image
# build runs in parallel with terraform apply.
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p bin
MYIP=$(curl -s https://checkip.amazonaws.com)

( docker buildx build --platform linux/amd64 -t hw10-kvnode:amd64 --load . >bin/build.log 2>&1 &&
  docker save hw10-kvnode:amd64 | gzip >bin/kvnode-image.tar.gz && echo "image ready" ) &
BUILD=$!
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/loadtest-linux ./cmd/loadtest
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -tags integration -o bin/integration-linux.test ./tests/integration

terraform -chdir=terraform init -input=false >/dev/null
terraform -chdir=terraform apply -auto-approve -input=false -var "my_ip_cidr=${MYIP}/32"
wait $BUILD

terraform -chdir=terraform output -json public_ips | python3 -c 'import json,sys;print(" ".join(json.load(sys.stdin)))' >bin/public_ips
terraform -chdir=terraform output -json private_ips | python3 -c 'import json,sys;print(" ".join(json.load(sys.stdin)))' >bin/private_ips
date +%s >bin/aws_up_at
echo "public: $(cat bin/public_ips)"
echo "private: $(cat bin/private_ips)"
