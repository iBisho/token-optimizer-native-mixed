"""Fork: counted_subagents.walk / index_results reuse results per file state.

The counted engine walks the same transcripts several times per dashboard
build. walk and index_results return the native result (toidx compute,
kind "counted") or an in-process memo keyed by the file's size and mtime;
the lists they return must be the plain Python result, fresh each time.
"""
from __future__ import annotations

import json
import re
import sys
from datetime import datetime
from pathlib import Path
from types import SimpleNamespace

import pytest

SCRIPTS = Path(__file__).resolve().parent.parent / "skills" / "token-optimizer" / "scripts"
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

from _measure import counted_subagents as cs, native_compute  # noqa: E402

FACADE = SimpleNamespace(
    _COUNTED_MARKER_RX=re.compile(r"Full result archived(?: \(([0-9,]+) chars\))?"),
    json=json, datetime=datetime,
    _usage_request_key=lambda d, m: d.get("requestId") or m.get("id"),
    _context_token_count=lambda u: sum(int(u.get(k) or 0) for k in (
        "input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens")),
)


def _rec(ts, rid, tokens):
    return {"type": "assistant", "timestamp": ts, "requestId": rid,
            "message": {"model": "claude-x", "usage": {"input_tokens": tokens},
                        "content": [{"type": "tool_use", "id": "toolu_" + rid, "name": "Bash",
                                     "input": {"command": "ls"}}]}}


def _result(ts, rid):
    return {"type": "user", "timestamp": ts, "message": {"content": [
        {"type": "tool_result", "tool_use_id": "toolu_" + rid, "content": "[Full result archived (1,200 chars)"}]}}


@pytest.fixture
def transcript(tmp_path, monkeypatch):
    monkeypatch.setenv("TOKEN_OPTIMIZER_NATIVE_INDEX", "1")
    monkeypatch.setenv("TOKEN_OPTIMIZER_TOIDX", str(tmp_path / "no-toidx"))
    monkeypatch.setattr(cs, "_MEMO", {})
    path = tmp_path / "s.jsonl"
    path.write_text(json.dumps(_rec("2026-01-05T10:00:00Z", "a", 5)) + "\n"
                    + json.dumps(_result("2026-01-05T10:00:01Z", "a")) + "\n", encoding="utf-8")
    calls = _Calls()
    walk, index = cs.walk_transcript, cs.index_transcript_results
    monkeypatch.setattr(cs, "walk_transcript", lambda *a: calls.add("walk") or walk(*a))
    monkeypatch.setattr(cs, "index_transcript_results", lambda *a: calls.add("index") or index(*a))
    return path, calls


class _Calls(dict):
    def add(self, key):
        self[key] = self.get(key, 0) + 1


def test_memo_hits_copies_and_invalidation(transcript):
    path, calls = transcript
    first = cs.walk(FACADE, path)
    assert first[0] == [(datetime(2026, 1, 5, 10, 0), "claude-x", 5, (0, 0, 0, 0))]
    first[0].clear()  # a caller mutating its copy must not reach the memo
    assert cs.walk(FACADE, path) == cs.walk_transcript(FACADE, path)
    assert calls["walk"] == 2  # one memo fill, plus the direct reference call above
    assert cs.index_results(path, False) == [(datetime(2026, 1, 5, 10, 0, 1), "toolu_a", "Bash", "ls", 1200)]
    cs.index_results(path, False).clear()
    assert len(cs.index_results(path, False)) == 1 and calls["index"] == 1
    # collect_markers and sidechain are separate entries
    cs.walk(FACADE, path, True)
    cs.walk(FACADE, path, sidechain=True)
    assert calls["walk"] == 4
    # the file changes: recomputed
    with path.open("a", encoding="utf-8") as fh:
        fh.write(json.dumps(_rec("2026-01-05T09:00:00Z", "b", 7)) + "\n")
    assert [t[2] for t in cs.walk(FACADE, path)[0]] == [7, 5]
    assert calls["walk"] == 5


def test_off_without_native_index(transcript, monkeypatch):
    path, calls = transcript
    monkeypatch.setenv("TOKEN_OPTIMIZER_NATIVE_INDEX", "0")
    cs.walk(FACADE, path)
    cs.walk(FACADE, path)
    cs.index_results(path, False)
    cs.index_results(path, False)
    assert calls == {"walk": 2, "index": 2} and cs._MEMO == {}


def test_native_result_decoded_and_markers_fallback(transcript, monkeypatch):
    path, calls = transcript
    data = {"turns": [["2026-01-05T10:00:00", "m", 3, [1, 0, 1, 2]], ["2026-01-05T10:00:02", None, None, None]],
            "compacts": ["2026-01-05T09:00:00"], "markers": None,
            "results": [["2026-01-05T10:00:01", None, None, None, None]]}
    monkeypatch.setattr(native_compute, "counted", lambda p, side: json.loads(json.dumps(data)))
    turns, compacts, markers = cs.walk(FACADE, path)
    assert turns == [(datetime(2026, 1, 5, 10, 0), "m", 3, (1, 0, 1, 2)), (datetime(2026, 1, 5, 10, 0, 2), None, None, None)]
    assert compacts == [datetime(2026, 1, 5, 9, 0)] and markers == []
    assert cs.index_results(path, False) == [(datetime(2026, 1, 5, 10, 0, 1), None, None, None, None)]
    assert calls == {}
    # markers null: Python must collect them itself
    assert cs.walk(FACADE, path, True) == cs.walk_transcript(FACADE, path, True)
    assert calls["walk"] == 2
