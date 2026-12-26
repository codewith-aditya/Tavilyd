"""Load test for a discovery backend (SearXNG or any drop-in).

Answers the two questions a search backend has to answer before it can sit in front of
tavilyd: how long one query takes, and how many of them it can do at once before the
error rate climbs.

  python3 bench/load_discovery.py                    # 12 queries, 1 at a time
  python3 bench/load_discovery.py --concurrency 8    # 8 in flight
  BASE=http://127.0.0.1:8888/search python3 bench/load_discovery.py
"""
import argparse
import json
import os
import statistics
import threading
import time
import urllib.parse
import urllib.request

QUERIES = [
    "raft consensus algorithm",
    "go context cancellation",
    "kubernetes readiness probe",
    "python asyncio gather",
    "postgres vacuum full",
    "redis sorted set leaderboard",
    "rust borrow checker explained",
    "nginx upstream keepalive",
    "bm25 vs cross encoder reranking",
    "docker compose healthcheck",
    "sqlite wal mode",
    "http2 server push",
]


def one(base, query, timeout):
    url = base + "?" + urllib.parse.urlencode({"q": query, "format": "json"})
    req = urllib.request.Request(url, headers={"Accept": "application/json",
                                               "User-Agent": "tavilyd-load/1.0"})
    start = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
            status = resp.status
    except Exception as exc:  # noqa: BLE001 - a load test reports errors, it does not die
        return {"ok": False, "ms": (time.perf_counter() - start) * 1000, "error": str(exc)[:70]}
    ms = (time.perf_counter() - start) * 1000
    if status != 200:
        return {"ok": False, "ms": ms, "error": f"status {status}"}
    try:
        data = json.loads(raw.decode("utf-8", "replace"))
    except Exception:
        return {"ok": False, "ms": ms, "error": "bad json"}
    return {"ok": True, "ms": ms, "n": len(data.get("results") or []),
            "unresp": len(data.get("unresponsive_engines") or [])}


def pct(xs, p):
    if not xs:
        return 0.0
    xs = sorted(xs)
    return xs[min(len(xs) - 1, int(round((p / 100) * (len(xs) - 1))))]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", default=os.environ.get("BASE", "http://127.0.0.1:8899/search"))
    ap.add_argument("--concurrency", type=int, default=1)
    ap.add_argument("--rounds", type=int, default=1)
    ap.add_argument("--timeout", type=float, default=30.0)
    args = ap.parse_args()

    print(f"base={args.base} concurrency={args.concurrency} rounds={args.rounds}")
    results = []
    started = time.perf_counter()

    for rnd in range(args.rounds):
        queue = list(QUERIES)
        lock = threading.Lock()

        def worker():
            while True:
                with lock:
                    if not queue:
                        return
                    q = queue.pop(0)
                r = one(args.base, q, args.timeout)
                with lock:
                    results.append(r)

        threads = [threading.Thread(target=worker) for _ in range(max(1, args.concurrency))]
        for t in threads:
            t.start()
        for t in threads:
            t.join()

    wall = time.perf_counter() - started
    ok = [r for r in results if r["ok"]]
    bad = [r for r in results if not r["ok"]]
    lats = [r["ms"] for r in ok]

    print(f"\nrequests : {len(results)} in {wall:.1f}s  ->  {len(results)/wall:.2f} req/s wall")
    print(f"ok       : {len(ok)}  ({100*len(ok)/max(1,len(results)):.1f}%)")
    if lats:
        print(f"latency  : p50 {pct(lats,50):.0f}ms  p95 {pct(lats,95):.0f}ms  "
              f"mean {statistics.mean(lats):.0f}ms  max {max(lats):.0f}ms")
        print(f"results  : mean {statistics.mean([r['n'] for r in ok]):.1f} per query, "
              f"unresponsive engines mean {statistics.mean([r['unresp'] for r in ok]):.1f}")
    for r in bad[:5]:
        print(f"  error: {r['error']}")


if __name__ == "__main__":
    main()
