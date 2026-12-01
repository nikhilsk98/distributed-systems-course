#!/usr/bin/env bash
# Tear everything down. Safe to run at any time, even if nothing exists.
set -uo pipefail
cd "$(dirname "$0")/.."
terraform -chdir=terraform destroy -auto-approve -input=false -var "my_ip_cidr=0.0.0.0/32" || true
[ -f bin/aws_up_at ] && echo "instance uptime ~ $(( ($(date +%s) - $(cat bin/aws_up_at)) / 60 )) min (x6 instances)"
echo "--- leftover check"
aws ec2 describe-instances --filters Name=tag:Project,Values=hw10 Name=instance-state-name,Values=pending,running,stopping,stopped \
  --query 'Reservations[].Instances[].InstanceId' --output text
aws ec2 describe-key-pairs --filters Name=key-name,Values=hw10-kv --query 'KeyPairs[].KeyName' --output text
aws ec2 describe-security-groups --filters Name=group-name,Values=hw10-kv --query 'SecurityGroups[].GroupId' --output text
echo "--- (empty lines above mean nothing is left)"
