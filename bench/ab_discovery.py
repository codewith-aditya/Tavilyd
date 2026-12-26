"""A/B: tavilyd's two candidate discovery backends.

Same queries, same box, sequential so the numbers are comparable. Reports latency
percentiles, result counts, the engine mix per backend, and how much of the top-10
they actually agree on.

  python3 ab_search.py
"""
import json
import os
import statistics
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
]

# Two endpoints, whatever they are. Read from the environment so this file cannot lie
# about what it compared: on the dev box port 8888 was already running the Go
# metasearch binary, so the first run compared the engine with itself and reported
# identical result counts. Set NAME_A/NAME_B to the truth before quoting a number.
BASE_A = os.environ.get("BASE_A", "http://127.0.0.1:8899/search")
BASE_B = os.environ.get("BASE_B", "http://127.0.0.1:8888/search")
NAME_A = os.environ.get("NAME_A", "A")
NAME_B = os.environ.get("NAME_B", "B")
BACKENDS = {NAME_A: BASE_A, NAME_B: BASE_B}

ROUNDS = 2


def fetch(base, query, timeout=30):
    url = base + "?" + urllib.parse.urlencode({"q": query, "format": "json"})
    req = urllib.request.Request(url, headers={"Accept": "application/json",
                                               "User-Agent": "tavilyd-bench/1.0"})
    start = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
            status = resp.status
    except Exception as exc:  # noqa: BLE001 - a benchmark must survive errors
        return {"status": 0, "error": str(exc)[:80], "ms": (time.perf_counter() - start) * 1000,
                "n": 0, "urls": [], "engines": {}}
    elapsed = (time.perf_counter() - start) * 1000
    try:
        data = json.loads(raw.decode("utf-8", "replace"))
    except Exception as exc:  # noqa: BLE001
        return {"status": status, "error": "bad json: " + str(exc)[:60], "ms": elapsed,
                "n": 0, "urls": [], "engines": {}}
    results = data.get("results") or []
    engines = {}
    for r in results:
        e = r.get("engine") or "?"
        engines[e] = engines.get(e, 0) + 1
    return {
        "status": status,
        "ms": elapsed,
        "n": len(results),
        "urls": [r.get("url", "") for r in results[:10]],
        "engines": engines,
        "unresponsive": len(data.get("unresponsive_engines") or []),
    }


def pct(values, p):
    if not values:
        return 0.0
    values = sorted(values)
    idx = min(len(values) - 1, int(round((p / 100) * (len(values) - 1))))
    return values[idx]


def main():
    rows = {name: [] for name in BACKENDS}
    per_query = []

    for rnd in range(1, ROUNDS + 1):
        for q in QUERIES:
            line = {"query": q, "round": rnd}
            for name, base in BACKENDS.items():
                res = fetch(base, q)
                rows[name].append(res)
                line[name] = res
            per_query.append(line)
            a, b = line[NAME_A], line[NAME_B]
            print(f"  r{rnd} {q[:34]:34} {NAME_A} {a['ms']:6.0f}ms n={a['n']:3} | "
                  f"{NAME_B} {b['ms']:6.0f}ms n={b['n']:3}")

    print("\n=== summary ===")
    print(f"{'backend':12} {'ok':>4} {'p50 ms':>7} {'p95 ms':>7} {'mean ms':>7} "
          f"{'results/q':>9} {'unresp':>6}")
    for name in BACKENDS:
        rs = rows[name]
        ok = [r for r in rs if r["status"] == 200]
        lats = [r["ms"] for r in ok]
        n = statistics.mean([r["n"] for r in ok]) if ok else 0
        unresp = statistics.mean([r.get("unresponsive", 0) for r in ok]) if ok else 0
        print(f"{name:12} {len(ok):>4} {pct(lats, 50):>7.0f} {pct(lats, 95):>7.0f} "
              f"{(statistics.mean(lats) if lats else 0):>7.0f} {n:>9.1f} {unresp:>6.1f}")

    # agreement on the top-10 urls, per query
    overlaps = []
    for line in per_query:
        a = set(line[NAME_A]["urls"])
        b = set(line[NAME_B]["urls"])
        if a and b:
            overlaps.append(len(a & b) / len(a | b))
    if overlaps:
        print(f"\ntop-10 URL overlap (Jaccard): mean {statistics.mean(overlaps):.2f}, "
              f"max {max(overlaps):.2f}, min {min(overlaps):.2f}")

    # which engines actually answered
    for name in BACKENDS:
        mix = {}
        for r in rows[name]:
            for e, c in r.get("engines", {}).items():
                mix[e] = mix.get(e, 0) + c
        top = sorted(mix.items(), key=lambda kv: -kv[1])[:6]
        print(f"{name:12} engines: " + ", ".join(f"{e}({c})" for e, c in top))

    failures = [(name, r) for name in BACKENDS for r in rows[name] if r["status"] != 200]
    if failures:
        print("\nfailures:")
        for name, r in failures:
            print(f"  {name}: status={r['status']} {r.get('error', '')}")


if __name__ == "__main__":
    main()
