"""Find a session-specific counterfactual auto-compaction threshold.

``resolve(model, largest)`` (optional) returns the user's effective compaction
settings for a model as ``{"tokens", "model_window"}`` (env >
modelSettings.autoCompactWindow > autoCompactWindow > model default, see
_measure/audit._resolve_compact_window). Without it, a context-size heuristic
stands in: 1M window when the session passed 200K, else 200K.
"""
import json
import math
import os

# Fork: _scan results per file state. A prompt_tokens callable with a
# `memo_key` attribute (stable for this process) is memoized in-process per
# (path, size, mtime_ns, memo_key); one that also has a `persist_key` (a
# digest of everything that decides prompt_tokens) is kept on disk in the
# store set by use_store(). A result is kept only when the file had the same
# size and mtime before and after the read. Fail-open: any error reads the
# file as before.
_SCAN_MEMO = {}
_SCAN_MEMO_MAX = 256
_STORE = {"path": None, "data": None, "dirty": False}
_STORE_VERSION = 1
_STORE_MAX = 512


def _stamp(path):
    try:
        key = os.path.normcase(os.path.abspath(os.fspath(path)))
        st = os.stat(key)
        return key, st.st_size, st.st_mtime_ns
    except (OSError, TypeError, ValueError):
        return None


def use_store(path):
    """Persist _scan results in this JSON file (None: in-process only)."""
    path = os.fspath(path) if path is not None else None
    if path != _STORE["path"]:
        _STORE.update(path=path, data=None, dirty=False)


def _store():
    if _STORE["data"] is None:
        data = {}
        try:
            with open(_STORE["path"], encoding="utf-8") as stream:
                raw = json.load(stream)
            if isinstance(raw, dict) and raw.get("version") == _STORE_VERSION and isinstance(raw.get("scans"), dict):
                data = raw["scans"]
        except (OSError, ValueError, TypeError):
            pass
        _STORE["data"] = data
    return _STORE["data"]


def flush_store():
    """Write the store when _scan added entries. Never raises."""
    if not _STORE["dirty"] or not _STORE["path"] or _STORE["data"] is None:
        return
    _STORE["dirty"] = False
    data = _STORE["data"]
    while len(data) > _STORE_MAX:
        data.pop(next(iter(data)))
    tmp = "%s.%d.tmp" % (_STORE["path"], os.getpid())
    try:
        os.makedirs(os.path.dirname(_STORE["path"]) or ".", exist_ok=True)
        with open(tmp, "w", encoding="utf-8") as stream:
            json.dump({"version": _STORE_VERSION, "scans": data}, stream)
        os.replace(tmp, _STORE["path"])
    except (OSError, TypeError, ValueError):
        try:
            os.unlink(tmp)
        except OSError:
            pass


def _plain_number(v):
    return type(v) in (int, float) and (type(v) is int or math.isfinite(v))


def _storable(result):
    observed, largest, model = result
    return (all(_plain_number(v) for v in observed) and type(largest) is int
            and (model is None or type(model) is str))


def _scan(path, prompt_tokens):
    memo_key = getattr(prompt_tokens, "memo_key", None)
    stamp = _stamp(path) if memo_key is not None else None
    if stamp is None:
        return _scan_file(path, prompt_tokens)
    key = stamp + (memo_key,)
    hit = _SCAN_MEMO.get(key)
    if hit is not None:
        return list(hit[0]), hit[1], hit[2]
    persist_key = getattr(prompt_tokens, "persist_key", None)
    skey = json.dumps([stamp[0], stamp[1], stamp[2], persist_key]) if persist_key and _STORE["path"] else None
    if skey is not None:
        try:
            entry = _store().get(skey)
            if isinstance(entry, list) and len(entry) == 3 and isinstance(entry[0], list):
                result = (list(entry[0]), entry[1], entry[2])
                if _storable(result):
                    _remember(key, result)
                    return list(result[0]), result[1], result[2]
        except Exception:
            pass
    result = _scan_file(path, prompt_tokens)
    if _stamp(path) == stamp:
        _remember(key, result)
        if skey is not None and _storable(result):
            try:
                _store()[skey] = [list(result[0]), result[1], result[2]]
                _STORE["dirty"] = True
            except Exception:
                pass
    return list(result[0]), result[1], result[2]


def _remember(key, result):
    if len(_SCAN_MEMO) >= _SCAN_MEMO_MAX:
        _SCAN_MEMO.pop(next(iter(_SCAN_MEMO)))
    _SCAN_MEMO[key] = (tuple(result[0]), result[1], result[2])


def _scan_file(path, prompt_tokens):
    observed = []
    largest = 0
    model = None
    with open(path, encoding="utf-8", errors="replace") as stream:
        for line in stream:
            try:
                record = json.loads(line)
            except (ValueError, TypeError):
                continue
            if not isinstance(record, dict) or record.get("isSidechain"):
                continue
            meta = record.get("compactMetadata")
            if (record.get("type") == "system" and record.get("subtype") == "compact_boundary"
                    and isinstance(meta, dict) and meta.get("trigger") == "auto"):
                value = meta.get("preTokens")
                if isinstance(value, (int, float)) and not isinstance(value, bool) and value > 0:
                    observed.append(value)
            elif record.get("type") == "assistant":
                message = record.get("message")
                usage = message.get("usage") if isinstance(message, dict) else None
                if isinstance(usage, dict):
                    largest = max(largest, prompt_tokens(usage))
                    model = message.get("model") or model
    return observed, largest, model


def _resolved(largest, model, resolve, key):
    if resolve is not None:
        try:
            value = (resolve(model, largest) or {}).get(key)
            if isinstance(value, (int, float)) and value > 0:
                return int(value)
        except Exception:
            pass
    return 967000 if largest > 200000 else 167000


def threshold(path, prompt_tokens, resolve=None):
    try:
        observed, largest, model = _scan(path, prompt_tokens)
    except OSError:
        return None, None
    if observed:
        return min(observed), "observed_auto"
    return _resolved(largest, model, resolve, "tokens"), "fallback"


def window_limit(path, prompt_tokens, resolve=None):
    """Hard ceiling: the session model's context window, ignoring observed compactions."""
    try:
        _observed, largest, model = _scan(path, prompt_tokens)
    except OSError:
        return None
    return _resolved(largest, model, resolve, "model_window")


def window_for(context_tokens, model=None, resolve=None):
    """Context-window ceiling for a session that reached ``context_tokens``."""
    return _resolved(int(context_tokens or 0), model, resolve, "model_window")


def compaction_window(context_tokens, model=None, resolve=None):
    """The user's effective auto-compaction point for a session's model."""
    return _resolved(int(context_tokens or 0), model, resolve, "tokens")
