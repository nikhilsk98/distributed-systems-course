"""Shared helpers for the HW8 extra experiments (stdlib only).

Results leave a one-off Fargate task through CloudWatch Logs. A Docker log
line is split at 16 KB, so emit() prints the JSON in numbered chunks
("OUTPUT i/n <text>") that scripts/aws_run.py stitches back together.
"""
import http.client
import json
import math
import time
from urllib.parse import urlparse

CHUNK = 8000


class Client:
    """One keep-alive HTTP connection per thread, reopened on error."""

    def __init__(self, base_url, timeout=10):
        u = urlparse(base_url)
        self.host, self.port, self.timeout = u.hostname, u.port or 80, timeout
        self.conn = None

    def request(self, method, path, body=None, headers=None):
        payload = json.dumps(body).encode() if body is not None else None
        h = dict(headers or {})
        if payload:
            h["Content-Type"] = "application/json"
        for attempt in (1, 2):
            if self.conn is None:
                self.conn = http.client.HTTPConnection(self.host, self.port, timeout=self.timeout)
            try:
                self.conn.request(method, path, body=payload, headers=h)
                resp = self.conn.getresponse()
                return resp.status, resp.read()
            except (http.client.HTTPException, OSError):
                self.conn.close()
                self.conn = None
                if attempt == 2:
                    raise

    def timed(self, method, path, body=None, headers=None):
        """-> (ms, status, raw). status 0 = no response (timeout, refused)."""
        t = time.perf_counter()
        try:
            status, raw = self.request(method, path, body, headers)
        except Exception as exc:
            status, raw = 0, str(exc).encode()
        return (time.perf_counter() - t) * 1000.0, status, raw

    def json(self, method, path, body=None):
        status, raw = self.request(method, path, body)
        if status >= 300:
            raise RuntimeError(f"{method} {path} -> {status}: {raw[:200]!r}")
        return json.loads(raw)


def pct(sorted_xs, p):
    """Percentile with linear interpolation (same method as analysis/analyze.py)."""
    if not sorted_xs:
        return None
    k = (len(sorted_xs) - 1) * p / 100.0
    lo, hi = math.floor(k), math.ceil(k)
    return sorted_xs[lo] + (sorted_xs[hi] - sorted_xs[lo]) * (k - lo)


def stats(xs):
    s = sorted(xs)
    if not s:
        return {"count": 0}
    r = lambda v: round(v, 3)
    return {"count": len(s), "mean": r(sum(s) / len(s)), "p50": r(pct(s, 50)), "p95": r(pct(s, 95)),
            "p99": r(pct(s, 99)), "max": r(s[-1]), "min": r(s[0])}


def quantiles(xs, step=1.0):
    """Downsampled distribution (one value per `step` percent) for CDF charts."""
    s = sorted(xs)
    if not s:
        return []
    n = int(100 / step)
    return [round(pct(s, i * step), 3) for i in range(n + 1)]


def emit(obj, out_path=None, stdout=False):
    text = json.dumps(obj, separators=(",", ":"))
    if out_path:
        with open(out_path, "w") as f:
            json.dump(obj, f, indent=2)
    if stdout:
        parts = [text[i:i + CHUNK] for i in range(0, len(text), CHUNK)] or [""]
        for i, part in enumerate(parts):
            print(f"OUTPUT {i + 1}/{len(parts)} {part}", flush=True)
