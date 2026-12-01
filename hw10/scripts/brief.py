"""Print a one-line digest of a loadtest JSON summary read from stdin."""
import json
import sys

s = json.load(sys.stdin)
r, w = s["read"], s["write"]
print(f"   {s['throughput_ops_s']:.0f} ops/s  read p50={r['p50_ms']:.1f}ms p99={r['p99_ms']:.1f}ms"
      f"  write p50={w['p50_ms']:.1f}ms p99={w['p99_ms']:.1f}ms  errors r={r['errors']} w={w['errors']}")
