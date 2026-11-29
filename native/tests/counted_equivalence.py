"""Compare the native counted walks (toidx compute, kind "counted") with the
untouched Python passes of counted_subagents.

    python native/tests/counted_equivalence.py [days]

For every transcript of the last N days (main files as parents, their
sub-agent files as sidechains, and each file the other way too):

- counted_subagents.walk with and without collect_markers,
- counted_subagents.index_results (the per-session sub-agent rollup
  SessionScope builds from the parent and every sub-agent file),

native against the Python code reading the raw file
(TOKEN_OPTIMIZER_NATIVE_INDEX=0). Equality is strict: same types (tuples vs
lists, int vs float vs bool, naive datetimes) and the same values; a Python
exception must be matched by the same exception. Then, for the last 7 days,
SessionScope of every counted session and _counted_window_summary with the
native paths off and on. Exits 1 on any difference. Local only (reads the
real transcripts and trends DB).
"""
import os
import sys
import time
from collections import Counter
from datetime import datetime, timedelta, timezone
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "skills" / "token-optimizer" / "scripts"))

import measure  # noqa: E402,F401  (prepares the facade)
from _measure import _compat, counted_subagents as cs, native_compute, native_index  # noqa: E402

ENV = "TOKEN_OPTIMIZER_NATIVE_INDEX"


def strict_diff(a, b, path="$"):
    """First difference between a and b (types included), or None."""
    if type(a) is not type(b):
        return f"{path}: type {type(a).__name__} != {type(b).__name__} ({a!r:.80} / {b!r:.80})"
    if isinstance(a, dict):
        if list(a) != list(b):
            return f"{path}: keys {list(a)[:8]} != {list(b)[:8]}"
        for k in a:
            d = strict_diff(a[k], b[k], f"{path}.{k}")
            if d:
                return d
        return None
    if isinstance(a, (list, tuple)):
        if len(a) != len(b):
            return f"{path}: len {len(a)} != {len(b)}"
        for i, (x, y) in enumerate(zip(a, b)):
            d = strict_diff(x, y, f"{path}[{i}]")
            if d:
                return d
        return None
    if a != b:
        return f"{path}: {a!r:.80} != {b!r:.80}"
    return None


def outcome(fn):
    try:
        return ("ok", fn())
    except Exception as exc:  # the Python walk can raise (e.g. a marker of commas)
        return ("raised", type(exc).__name__, str(exc))


def python(fn):
    os.environ[ENV] = "0"
    try:
        return outcome(fn)
    finally:
        os.environ[ENV] = "1"


def native(fn):
    cs._MEMO.clear()
    return outcome(fn)


def scope_view(scope):
    return {"location": dict(sorted(scope.location.items())), "required": sorted(scope.required_subagents),
            "fail_closed": scope.fail_closed, "stats": scope.stats}


def main():
    days = int(sys.argv[1]) if len(sys.argv) > 1 else 30
    f = _compat.facade()
    assert native_index.binary() is not None, "build native/bin/toidx first"
    mains = [Path(p) for p, _m, _pr in f._find_all_jsonl_files(days)]
    subs = [s for p in mains for s in cs.subagent_files(p)]
    pairs = [(p, False) for p in mains] + [(s, True) for s in subs]
    pairs += [(p, not side) for p, side in pairs]  # the other way too
    print(f"{len(mains)} main transcripts, {len(subs)} sub-agent files from the last {days} days")

    t0 = time.perf_counter()
    native_compute.prepare_counted(pairs)
    print(f"  native prepare  {time.perf_counter() - t0:7.2f}s")

    failures, stats = [], Counter()
    t_py = t_go = 0.0
    for path, side in pairs:
        checks = [
            ("walk", lambda p=path, s=side: cs.walk(f, p, None, s)),
            ("walk+markers", lambda p=path, s=side: cs.walk(f, p, True, s)),
            ("index_results", lambda p=path, s=side: cs.index_results(p, s)),
        ]
        for label, fn in checks:
            for _attempt in range(3):  # a live session may grow between the reads
                s = time.perf_counter(); want = python(fn); t_py += time.perf_counter() - s
                s = time.perf_counter(); got = native(fn); t_go += time.perf_counter() - s
                diff = strict_diff(want, got)
                if diff is None:
                    break
                native_compute.prepare_counted([(path, side)])
            stats[label + (" sidechain" if side else "")] += 1
            if diff:
                failures.append(f"{path.name} {label} sidechain={side}: {diff}")
    print(f"  python {t_py:7.2f}s   native (load + decode) {t_go:7.2f}s")
    reasons = Counter(r for jk, r in native_compute.FALLBACKS.items() if jk[0] == "counted")
    served = sum(1 for jk in native_compute._RESULTS if jk[0] == "counted")
    print(f"  native counted results: {served}  fallbacks: {dict(reasons) or 0}")
    print(f"  checks: {dict(stats)}")

    # The engine on top: placements per session and the 7-day window summary.
    conn = f._init_trends_db()
    try:
        end = datetime.now(timezone.utc).replace(tzinfo=None)
        start = end - timedelta(days=7)
        candidates = list(f._counted_candidate_events(conn))
        by_session = {}
        for key, uuid, ts, *_rest in candidates:
            by_session.setdefault(uuid, []).append((key, ts))
        scopes = 0
        for uuid, events in by_session.items():
            path = f._counted_session_path(conn, uuid)
            if path is None:
                continue
            fn = lambda p=path, e=events: scope_view(cs.SessionScope(f, conn, p, e))  # noqa: E731
            for _attempt in range(3):
                diff = strict_diff(python(fn), native(fn))
                if diff is None:
                    break
            scopes += 1
            if diff:
                failures.append(f"SessionScope {uuid}: {diff}")
        fn = lambda: f._counted_window_summary(conn, start, end)  # noqa: E731
        for _attempt in range(3):
            diff = strict_diff(python(fn), native(fn))
            if diff is None:
                break
        if diff:
            failures.append(f"_counted_window_summary 7d: {diff}")
        print(f"  SessionScope sessions compared: {scopes}; 7-day window summary compared")
    finally:
        conn.close()

    for line in failures[:20]:
        print("  DIFF", line)
    print("OK" if not failures else f"FAILED: {len(failures)} differences")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
