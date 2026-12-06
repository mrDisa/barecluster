#!/usr/bin/env python3
"""Generate concurrent requests for an autoscaling demonstration."""
import argparse
import concurrent.futures
import time
import urllib.request

p = argparse.ArgumentParser()
p.add_argument("--url", default="http://127.0.0.1:8080/proxy/demo/work?ms=1000")
p.add_argument("--clients", type=int, default=16)
p.add_argument("--seconds", type=int, default=30)
a = p.parse_args()
if not 1 <= a.clients <= 256 or a.seconds < 1:
    p.error("clients must be 1..256, seconds must be positive")
end = time.monotonic() + a.seconds


def worker(_):
    ok = errors = 0
    while time.monotonic() < end:
        try:
            with urllib.request.urlopen(a.url, timeout=12) as res:
                res.read()
                ok += 1
        except OSError:
            errors += 1
    return ok, errors


with concurrent.futures.ThreadPoolExecutor(max_workers=a.clients) as pool:
    results = list(pool.map(worker, range(a.clients)))
print("Successful:", sum(v[0] for v in results), "Errors:", sum(v[1] for v in results))
