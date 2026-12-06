#!/usr/bin/env bash
# One line per scenario from a ChaosArena run report: name status points p95 err violations.
set -euo pipefail
F=${1:?run json}
jq -r '
  "run \(.run_id) score=\(.score) status=\(.status) early_exit=\(.early_exit)",
  (.scenarios[] | select(.name | startswith("HEALTH_PROBE") | not) |
    [ .name, .status, "pts=\(.points_awarded)",
      "p95=\(.metrics.p95_ms // "-")",
      "err=\(.metrics.error_rate // "-")",
      (if .metrics.extra then "extra=\(.metrics.extra | tostring)" else "" end),
      ([.. | objects | (.events? // .violations? // empty) | arrays | .[] | tostring | select(test("VIOLATION"))] | join(" | "))
    ] | join("  ")),
  (.scenarios | map(select(.name | startswith("HEALTH_PROBE")) | select(.status != "PASSED")) | if length > 0 then "FAILED PROBES: \(map(.name) | join(","))" else empty end),
  "correctness=\([.scenarios[] | select(.name | test("^S([1-9]|10)_")) | .points_awarded] | add)  load=\([.scenarios[] | select(.name | test("^S1[1-9]_")) | .points_awarded] | add)"
' "$F"
