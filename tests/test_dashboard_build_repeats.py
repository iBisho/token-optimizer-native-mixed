"""A dashboard build must not re-read transcripts it has no use for.

The weekly activity price parsed every transcript ever recorded to find
activity inside a seven-day window. The tests below check the read counts,
and check that the priced result equals the one with the skip turned off.

(Fork: upstream's transcript_product memo tests are not ported; the fork
replays native product events instead.)
"""
from __future__ import annotations

import collections
import importlib.util
import json
import os
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path

import pytest

from helpers.measure_split import exec_source_module as _split_exec_module

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"


@pytest.fixture()
def measure(tmp_path, monkeypatch):
    monkeypatch.setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", str(tmp_path / "snapshot"))
    monkeypatch.syspath_prepend(str(SCRIPTS))
    sys.modules.pop("measure", None)
    spec = importlib.util.spec_from_file_location("measure", SCRIPTS / "measure.py")
    mod = importlib.util.module_from_spec(spec)
    sys.modules["measure"] = mod
    _split_exec_module(mod)
    yield mod
    sys.modules.pop("measure", None)


NOW = datetime(2026, 9, 10, 12, 0, tzinfo=timezone.utc)


def _z(dt):
    return dt.isoformat().replace("+00:00", "Z")


def _call(ts, call_id, name, rid=None):
    rid = rid or "r-" + str(call_id)
    return {"type": "assistant", "timestamp": _z(ts) if ts else None, "requestId": rid,
            "message": {"id": "m-" + rid, "role": "assistant", "model": "claude-opus-4-6",
                        "content": [{"type": "tool_use", "id": call_id, "name": name, "input": {}}],
                        "usage": {"input_tokens": 100, "output_tokens": 20}}}


def _write(path, records, extra_lines=()):
    path.parent.mkdir(parents=True, exist_ok=True)
    lines = [json.dumps(r) for r in records] + list(extra_lines)
    path.write_text("\n".join(lines) + "\n", encoding="utf-8")
    return path


def _price_fixture(measure, tmp_path):
    """Three sessions: one recent, one settled long ago, one settled parent
    whose subagent ran inside the window."""
    start = NOW - timedelta(days=3)
    end = NOW
    d = tmp_path / "projects" / "-repo"
    recent = _write(d / "recent.jsonl", [_call(NOW - timedelta(days=1), "t1", "Read", rid="q1")])
    settled = _write(d / "settled.jsonl", [_call(NOW - timedelta(days=20), "t2", "Read", rid="q2")])
    parent = _write(d / "parent.jsonl", [_call(NOW - timedelta(days=20), "t3", "Read", rid="q3")])
    child = _write(d / "parent" / "subagents" / "agent-1.jsonl",
                   [_call(NOW - timedelta(days=1), "t4", "Read", rid="q4")])
    for p, when in ((recent, NOW - timedelta(days=1)), (settled, NOW - timedelta(days=20)),
                    (parent, NOW - timedelta(days=20)), (child, NOW - timedelta(days=1))):
        os.utime(p, (when.timestamp(), when.timestamp()))
    conn = measure._init_trends_db()
    for p in (recent, settled, parent):
        conn.execute("INSERT INTO session_log (jsonl_path,date,input_tokens,output_tokens,api_calls) VALUES (?,?,?,?,?)",
                     (str(p), "2026-08-01", 1, 0, 1))
    conn.commit()
    monkeypatch_children = {str(parent): [child]}
    return conn, start, end, (recent, settled, parent, child), monkeypatch_children


def test_weekly_price_skips_transcripts_settled_before_the_window(measure, tmp_path, monkeypatch):
    from _measure import weekly_activity
    conn, start, end, (recent, settled, parent, child), kids = _price_fixture(measure, tmp_path)
    monkeypatch.setattr(measure, "_find_all_jsonl_files", lambda days=None: [])
    monkeypatch.setattr(measure, "_find_subagent_jsonl_files", lambda p: kids.get(str(p), []))
    parses = collections.Counter()
    real_parse = measure._parse_session_jsonl

    def counting_parse(filepath, window_start=None, window_end=None):
        parses[Path(filepath).name] += 1
        return real_parse(filepath, window_start=window_start, window_end=window_end)

    monkeypatch.setattr(measure, "_parse_session_jsonl", counting_parse)
    measure._parse_session_jsonl_cache.clear()
    fast = measure._price_parent_activity_window(conn, start, end, "anthropic")
    assert parses == {"recent.jsonl": 1, "parent.jsonl": 1, "agent-1.jsonl": 1}

    # The skip only drops work: with it off, every file is parsed and the
    # priced result is the same, value for value.
    parses.clear()
    measure._parse_session_jsonl_cache.clear()
    monkeypatch.setattr(weekly_activity, "_settled_before", lambda paths, start: False)
    full = measure._price_parent_activity_window(conn, start, end, "anthropic")
    conn.close()
    assert parses["settled.jsonl"] == 1
    assert json.dumps(fast, sort_keys=True) == json.dumps(full, sort_keys=True)
    # The recent session and the settled parent (through its subagent) count.
    assert fast["sessions"] == 2 and fast["coverage"]["total_sessions"] == 2


def test_weekly_prepare_skips_settled_transcripts(measure, tmp_path, monkeypatch):
    # Fork: the native batch gets the same files the loop parses.
    from _measure import native_compute
    conn, start, end, (recent, settled, parent, child), kids = _price_fixture(measure, tmp_path)
    monkeypatch.setattr(measure, "_find_all_jsonl_files", lambda days=None: [])
    monkeypatch.setattr(measure, "_find_subagent_jsonl_files", lambda p: kids.get(str(p), []))
    batches = []
    monkeypatch.setattr(native_compute, "prepare_session",
                        lambda files, *a, **kw: batches.append(sorted(Path(f).name for f in files)))
    measure._price_parent_activity_window(conn, start, end, "anthropic")
    conn.close()
    assert batches == [["agent-1.jsonl", "parent.jsonl", "recent.jsonl"]]


def test_settled_check_reads_a_file_it_cannot_stat(tmp_path):
    from importlib import import_module
    sys.path.insert(0, str(SCRIPTS))
    weekly_activity = import_module("_measure.weekly_activity")
    old = _write(tmp_path / "old.jsonl", [])
    os.utime(old, (1, 1))
    start = datetime(2026, 9, 1, tzinfo=timezone.utc)
    assert weekly_activity._settled_before([old], start) is True
    assert weekly_activity._settled_before([old, tmp_path / "gone.jsonl"], start) is False
    os.utime(old, (start.timestamp() - 3600, start.timestamp() - 3600))
    assert weekly_activity._settled_before([old], start) is False  # inside the day of slack


def test_weekly_price_parses_a_symlinked_spelling_once(measure, tmp_path, monkeypatch):
    conn, start, end, (recent, settled, parent, child), kids = _price_fixture(measure, tmp_path)
    alias = tmp_path / "alias"
    try:
        alias.symlink_to(tmp_path / "projects", target_is_directory=True)
    except (OSError, NotImplementedError):
        conn.close()
        pytest.skip("symlinks unavailable")
    discovered = [alias / "-repo" / p.name for p in (recent, settled, parent)]
    monkeypatch.setattr(measure, "_find_all_jsonl_files",
                        lambda days=None: [(p, p.stat().st_mtime, "-repo") for p in discovered])
    monkeypatch.setattr(measure, "_find_subagent_jsonl_files", lambda p: kids.get(str(p), []))
    parses = collections.Counter()
    real_parse = measure._parse_session_jsonl

    def counting_parse(filepath, window_start=None, window_end=None):
        parses[os.path.realpath(str(filepath))] += 1
        return real_parse(filepath, window_start=window_start, window_end=window_end)

    monkeypatch.setattr(measure, "_parse_session_jsonl", counting_parse)
    measure._parse_session_jsonl_cache.clear()
    priced = measure._price_parent_activity_window(conn, start, end, "anthropic")
    conn.close()
    assert max(parses.values()) == 1
    assert priced["sessions"] == 2 and priced["coverage"]["total_sessions"] == 2
