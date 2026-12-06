#!/usr/bin/env bash
# Submit the live service to ChaosArena and print the run id.
set -euo pipefail
cd "$(dirname "$0")/.."
CA=http://chaosarena-alb-1300766788.us-west-2.elb.amazonaws.com
DNS=$(awk '{print $2}' bin/instance.txt)
curl -s -X POST "$CA/submit" -H 'Content-Type: application/json' \
  -d "{\"email\":\"shivakumar.nik@northeastern.edu\",\"nickname\":\"Nikhil\",\"base_url\":\"http://$DNS\",\"contract\":\"v1-album-store\"}"
