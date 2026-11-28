# Token Optimizer - Waste Detectors
# Each detector returns list[dict] with keys: name, confidence, evidence, savings_tokens, suggestion

# Fork: the transcript detectors (retry_churn, tool_cascade, looping,
# bad_decomposition, wasteful_thinking) each read and json-parsed the whole
# transcript. registry.run_all_detectors now, per session:
#  1. returns their results from a findings cache on disk when the transcript
#     (path, size, mtime_ns) and the detector sources are unchanged;
#  2. otherwise parses the transcript once for all five (up to 64 MB), or, for
#     transcripts over 16 MB with the native binary available, parses its
#     "detect" projection (native/toidx/detect.go: only the records and fields
#     these five read, raw values byte for byte);
#  3. without either (a direct call, a file over the limit, any error), each
#     detector reads the file exactly as before.
# The other detectors read config, cwd and session totals (and one writes
# state), so they always run.
import hashlib
import json
import math
import os
import sys
import tempfile
import time
from pathlib import Path

_RECORDS_KEY = "_jsonl_records"
_SOURCE_KEY = "_jsonl_source"  # projection the detectors read instead of jsonl_path
_READS_KEY = "_jsonl_full_reads"  # one item per detector pass that reached EOF
_PRELOAD_MAX_BYTES = 64 << 20  # bigger transcripts: one read per detector, as upstream
_PROJECT_MIN_BYTES = 16 << 20  # from here the native projection is cheaper to parse

TRANSCRIPT_DETECTORS = frozenset({
    "retry_churn", "tool_cascade", "looping", "bad_decomposition", "wasteful_thinking",
})
_CACHE_FORMAT = 1
_CACHE_MAX_AGE_S = 30 * 86400
_CACHE_MAX_FILES = 2000
_CODE_DIGEST = []  # memo: [digest] once computed
_PRUNED = []


def _read_records(path, done=None):
    with open(path, "r", encoding="utf-8", errors="replace") as f:
        for line in f:
            try:
                yield json.loads(line)
            except json.JSONDecodeError:
                continue
    if done is not None:
        done.append(1)


def jsonl_records(session_data):
    """The transcript's parsed lines, in order, skipping lines that are not JSON."""
    pre = session_data.get(_RECORDS_KEY)
    if pre is not None:
        return iter(pre)
    path = session_data.get(_SOURCE_KEY) or session_data["jsonl_path"]
    return _read_records(path, session_data.get(_READS_KEY))


# ---- findings cache -----------------------------------------------------------

def _cache_enabled():
    return (os.environ.get("TOKEN_OPTIMIZER_NATIVE_INDEX", "1") != "0"
            and os.environ.get("TOKEN_OPTIMIZER_DETECT_CACHE", "1") != "0")


def _findings_dir():
    from _measure import native_index
    return native_index._cache_root() / "detect" / "findings"


def _code_digest():
    """Detector sources plus the interpreter version (str.lower/split tables)."""
    if not _CODE_DIGEST:
        h = hashlib.sha256(f"{_CACHE_FORMAT}\0{sys.version_info[0]}.{sys.version_info[1]}\0".encode())
        for p in sorted(Path(__file__).resolve().parent.glob("*.py"), key=lambda p: p.name):
            h.update(p.name.encode("utf-8") + b"\0" + p.read_bytes() + b"\0")
        _CODE_DIGEST.append(h.hexdigest())
    return _CODE_DIGEST[0]


def _plain(v):
    """True when json.dumps/json.loads gives back exactly v (types included)."""
    t = type(v)
    if v is None or t is str or t is bool or t is int:
        return True
    if t is float:
        return math.isfinite(v)
    if t is list:
        return all(_plain(x) for x in v)
    if t is dict:
        return all(type(k) is str and _plain(x) for k, x in v.items())
    return False


def _entry_key(path, st):
    norm = os.path.normcase(os.path.abspath(os.fspath(path)))
    return {"v": _CACHE_FORMAT, "path": norm, "size": st.st_size,
            "mtime_ns": st.st_mtime_ns, "code": _code_digest()}


def _entry_file(key):
    return _findings_dir() / (hashlib.sha1(key["path"].encode("utf-8")).hexdigest()[:24] + ".json")


def _lookup(key):
    try:
        with open(_entry_file(key), "r", encoding="utf-8") as f:
            data = json.load(f)
        if data.get("key") != key:
            return None
        results = data["results"]
        if set(results) != TRANSCRIPT_DETECTORS or not all(type(r) is list for r in results.values()):
            return None
        return results
    except Exception:
        return None


def _prune(folder):
    if _PRUNED:
        return
    _PRUNED.append(1)
    now = time.time()
    entries = []
    for p in folder.iterdir():
        try:
            age = now - p.stat().st_mtime
            if p.suffix == ".tmp" and age > 3600 or p.suffix == ".json" and age > _CACHE_MAX_AGE_S:
                p.unlink()
            elif p.suffix == ".json":
                entries.append((age, p))
        except OSError:
            continue
    entries.sort()
    for _age, p in entries[_CACHE_MAX_FILES:]:
        try:
            p.unlink()
        except OSError:
            pass


def _store(key, results):
    try:
        if not _plain(results):
            return
        target = _entry_file(key)
        target.parent.mkdir(parents=True, exist_ok=True)
        fd, tmp = tempfile.mkstemp(dir=str(target.parent), prefix=target.stem + ".", suffix=".tmp")
        try:
            with os.fdopen(fd, "w", encoding="utf-8") as fh:
                json.dump({"key": key, "results": results}, fh, separators=(",", ":"))
            os.replace(tmp, target)
        except BaseException:
            try:
                os.unlink(tmp)
            except OSError:
                pass
            raise
        _prune(target.parent)
    except Exception:
        pass


# ---- one run of the transcript detectors -------------------------------------

class TranscriptRun:
    """State of one run_all_detectors call for the transcript detectors."""

    def __init__(self):
        self.cached = {}  # detector name -> results from the findings cache
        self.key = None  # findings-cache key when this run may be stored
        self.st = None
        self.projected = False
        self.preloaded = False
        self.reads = []
        self.added = []  # keys put into session_data


def _projection(path, st):
    """(projection path, stat it describes) of the native "detect" profile."""
    try:
        from _measure import native_index
        if not native_index.enabled():
            return None
        key = native_index._key(path)
        found = native_index._projection("detect", key, st)
        if found.is_file():
            return found, st
        native_index.warm([key], "detect")
        if found.is_file():
            return found, st
        st2 = os.stat(key)  # a live transcript may have grown meanwhile
        found = native_index._projection("detect", key, st2)
        return (found, st2) if found.is_file() else None
    except Exception:
        return None


def _load(session_data, run, source):
    try:
        if os.path.getsize(source) > _PRELOAD_MAX_BYTES:
            return False
        session_data[_RECORDS_KEY] = list(_read_records(source))
    except Exception:  # each detector then reads (and fails) on its own, as before
        session_data.pop(_RECORDS_KEY, None)
        return False
    run.added.append(_RECORDS_KEY)
    run.preloaded = True
    return True


def begin_transcript_run(session_data):
    """Cached results, or the transcript's records prepared for the detectors."""
    run = TranscriptRun()
    path = session_data.get("jsonl_path")
    if not path or _RECORDS_KEY in session_data or _SOURCE_KEY in session_data:
        return run
    try:
        run.st = os.stat(path)
    except Exception:
        return run  # each detector fails on its own, as before
    if _cache_enabled():
        try:
            run.key = _entry_key(path, run.st)
            hit = _lookup(run.key)
        except Exception:
            run.key = hit = None
        if hit is not None:
            run.cached = hit
            return run
    if run.st.st_size > _PROJECT_MIN_BYTES:
        found = _projection(path, run.st)
        if found is not None and _load(session_data, run, found[0]):
            run.projected = True
            if found[1] is not run.st:
                run.st = found[1]
                run.key = _entry_key(path, run.st) if run.key is not None else None
            return run
    if not _load(session_data, run, path):
        session_data[_READS_KEY] = run.reads
        run.added.append(_READS_KEY)
    return run


def end_transcript_run(session_data, run, fresh):
    """Drop the prepared records; store ``fresh`` (name -> results) when the
    five detectors all ran to completion over one unchanged transcript."""
    for k in run.added:
        session_data.pop(k, None)
    if run.key is None or set(fresh) != TRANSCRIPT_DETECTORS:
        return
    try:
        if not run.preloaded and len(run.reads) < len(TRANSCRIPT_DETECTORS):
            return  # a read failed part way (the detectors return [] on OSError)
        if not run.projected:
            st = os.stat(session_data["jsonl_path"])
            if (st.st_size, st.st_mtime_ns) != (run.st.st_size, run.st.st_mtime_ns):
                return  # changed while it was read
        _store(run.key, fresh)
    except Exception:
        pass
