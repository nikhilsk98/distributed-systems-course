#!/usr/bin/env bash
# Poll a ChaosArena run until completed (max ~8 min per call); saves bin/run-<id>.json.
set -uo pipefail
cd "$(dirname "$0")/.."
CA=http://chaosarena-alb-1300766788.us-west-2.elb.amazonaws.com
ID=${1:?run id}
for i in $(seq 1 24); do
  curl -s -m 20 "$CA/runs/$ID" > "bin/run-$ID.json"
  S=$(jq -r '.status // empty' "bin/run-$ID.json" 2>/dev/null)
  [[ "$S" == completed || "$S" == failed || "$S" == error ]] && { echo "status=$S"; exit 0; }
  sleep 20
done
echo "status=$S (still running)"
