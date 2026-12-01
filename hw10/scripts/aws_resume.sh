#!/usr/bin/env bash
# Resume an interrupted AWS session: re-ship the image, rerun only the
# missing LF runs (CONFIGS/RATIOS), then the leaderless part, then pull
# everything. Used after the leader overload in the W=1/90% run.
#   CONFIGS="1:5" RATIOS="0.90" scripts/aws_resume.sh
set -euo pipefail
cd "$(dirname "$0")/.."
DUR=${DUR:-45s} WARM=${WARM:-5s}
source scripts/aws_common.sh
OUT=results/aws
pids=()
for i in 0 1 2 3 4; do
  (until rsh "${PUB[$i]}" "sudo chmod 666 /var/run/docker.sock && docker info >/dev/null 2>&1"; do sleep 3; done
   scp $SSHOPT bin/kvnode-image.tar.gz ec2-user@"${PUB[$i]}":/tmp/img.tar.gz && rsh "${PUB[$i]}" "gunzip -c /tmp/img.tar.gz | docker load >/dev/null") &
  pids+=($!)
done
scp $SSHOPT scripts/run_matrix.sh ec2-user@"$LT":~/scripts/ & pids+=($!)
for p in "${pids[@]}"; do wait "$p"; done

start_cluster lf
rsh "$LT" "ulimit -n 65536; CONFIGS='1:5' RATIOS='0.90' scripts/run_matrix.sh lf out $DUR $WARM $LF_URLS ./loadtest-linux" | tee -a "$OUT/matrix_lf.log"
rsh "$LT" "ulimit -n 65536; CONFIGS='3:3' scripts/run_matrix.sh lf out $DUR $WARM $LF_URLS ./loadtest-linux" | tee -a "$OUT/matrix_lf.log"

start_cluster ll
rsh "$LT" "LL_URLS=$LF_URLS ./integration-linux.test -test.v -test.count=1 -test.run TestLeaderlessWindow" | tee "$OUT/tests_ll.txt"
rsh "$LT" "ulimit -n 65536; scripts/run_matrix.sh ll out $DUR $WARM $LF_URLS ./loadtest-linux" | tee "$OUT/matrix_ll.log"

for i in 0 1 2 3 4; do rsh "${PUB[$i]}" "curl -s localhost:8080/health"; echo; done >"$OUT/health_after.txt"
cat "$OUT/tests_lf.txt" "$OUT/tests_ll.txt" >"$OUT/tests.txt"
rsh "$LT" "cd out && tar czf - ." | tar xzf - -C "$OUT"
echo "results in $OUT"
