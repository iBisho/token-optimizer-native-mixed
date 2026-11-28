# Token Optimizer - Waste Detectors
# Each detector returns list[dict] with keys: name, confidence, evidence, savings_tokens, suggestion

# Fork: the transcript detectors (retry_churn, tool_cascade, looping,
# bad_decomposition, wasteful_thinking) each read and json-parsed the whole
# transcript. registry.run_all_detectors now parses it once and the detectors
# iterate those records; without them (a direct call, a file over the limit, a
# read that failed) each detector reads the file exactly as before.
import json
import os

_RECORDS_KEY = "_jsonl_records"
_PRELOAD_MAX_BYTES = 64 << 20  # bigger transcripts: one read per detector, as upstream


def _read_records(path):
    with open(path, "r", encoding="utf-8", errors="replace") as f:
        for line in f:
            try:
                yield json.loads(line)
            except json.JSONDecodeError:
                continue


def jsonl_records(session_data):
    """The transcript's parsed lines, in order, skipping lines that are not JSON."""
    pre = session_data.get(_RECORDS_KEY)
    return iter(pre) if pre is not None else _read_records(session_data["jsonl_path"])


def preload_records(session_data):
    """Parse the transcript once into session_data; True when it did."""
    path = session_data.get("jsonl_path")
    if not path or _RECORDS_KEY in session_data:
        return False
    try:
        if os.path.getsize(path) > _PRELOAD_MAX_BYTES:
            return False
        session_data[_RECORDS_KEY] = list(_read_records(path))
    except Exception:  # each detector then reads (and fails) on its own, as before
        return False
    return True
