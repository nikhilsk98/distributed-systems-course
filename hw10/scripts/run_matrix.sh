#!/usr/bin/env bash
# Run the load matrix for one database type.
#   scripts/run_matrix.sh lf|ll OUTDIR DURATION WARMUP TARGETS [LOADTEST_BIN]
# lf runs W5R1, W1R5, W3R3; ll runs W5R1 (leaderless). Each config is run at
# write ratios 0.01, 0.10, 0.50, 0.90. /config + /reset before every run.
set -euo pipefail
mode=$1 out=$2 dur=$3 warm=$4 targets=$5 bin=${6:-bin/loadtest}
first=${targets%%,*}
mkdir -p "$out"
if [ "$mode" = lf ]; then configs=${CONFIGS:-"5:1 1:5 3:3"}; else configs="5:1"; fi
for c in $configs; do
  w=${c%:*} r=${c#*:}
  for ratio in ${RATIOS:-0.01 0.10 0.50 0.90}; do
    name="${mode}_w${w}r${r}_wr${ratio#0.}"
    # let background replication from the previous run drain
    until curl -sf -m 5 "$first/health" | grep -q '"inflight_replications":0'; do sleep 1; done
    sleep 1
    curl -sf -m 10 --retry 3 -XPOST "$first/config" -d "{\"w\":$w,\"r\":$r}" >/dev/null
    curl -sf -m 10 --retry 3 -XPOST "$first/reset" >/dev/null
    echo "== $name"
    "$bin" -mode "$mode" -targets "$targets" -duration "$dur" -warmup "$warm" \
      -write-ratio "$ratio" -label "$name" -out "$out/$name.csv" -summary "$out/$name.json" \
      | python3 "$(dirname "$0")/brief.py"
  done
done
