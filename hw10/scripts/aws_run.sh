#!/usr/bin/env bash
# Deploy, test and measure on AWS, then pull results into results/aws/.
#   scripts/aws_run.sh [DURATION] [WARMUP]
set -euo pipefail
cd "$(dirname "$0")/.."
DUR=${1:-45s} WARM=${2:-5s}
source scripts/aws_common.sh
OUT=results/aws
mkdir -p "$OUT"

echo "waiting for docker on all instances"
for h in "${PUB[@]}"; do
  until rsh "$h" "sudo docker info >/dev/null 2>&1 && sudo chmod 666 /var/run/docker.sock"; do sleep 3; done
done

echo "shipping image to 5 nodes in parallel"
pids=()
for i in 0 1 2 3 4; do
  (scp $SSHOPT bin/kvnode-image.tar.gz ec2-user@"${PUB[$i]}":/tmp/img.tar.gz && rsh "${PUB[$i]}" "gunzip -c /tmp/img.tar.gz | docker load >/dev/null") &
  pids+=($!)
done
scp $SSHOPT bin/loadtest-linux bin/integration-linux.test scripts/run_matrix.sh scripts/brief.py ec2-user@"$LT":~/ &
pids+=($!)
for p in "${pids[@]}"; do wait "$p"; done
rsh "$LT" "mkdir -p scripts out && mv run_matrix.sh brief.py scripts/ && (command -v python3 >/dev/null || sudo dnf install -y python3 >/dev/null)"

# ---- Leader-Follower ----
start_cluster lf
rsh "$LT" "LF_URLS=$LF_URLS ./integration-linux.test -test.v -test.count=1 -test.run 'TestLeaderFollower|TestFollowerRejects|TestLocalReadWindow'" | tee "$OUT/tests_lf.txt"
rsh "$LT" "ulimit -n 65536; scripts/run_matrix.sh lf out $DUR $WARM $LF_URLS ./loadtest-linux" | tee "$OUT/matrix_lf.log"

# ---- Leaderless (same instances, restarted with different env) ----
start_cluster ll
rsh "$LT" "LL_URLS=$LF_URLS ./integration-linux.test -test.v -test.count=1 -test.run TestLeaderlessWindow" | tee "$OUT/tests_ll.txt"
rsh "$LT" "ulimit -n 65536; scripts/run_matrix.sh ll out $DUR $WARM $LF_URLS ./loadtest-linux" | tee "$OUT/matrix_ll.log"

for i in 0 1 2 3 4; do rsh "${PUB[$i]}" "curl -s localhost:8080/health"; echo; done >"$OUT/health_after.txt"
cat "$OUT/tests_lf.txt" "$OUT/tests_ll.txt" >"$OUT/tests.txt"
rsh "$LT" "cd out && tar czf - ." | tar xzf - -C "$OUT"
echo "results in $OUT"
