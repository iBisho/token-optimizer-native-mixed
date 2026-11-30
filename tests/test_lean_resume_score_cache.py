"""Fork: verified lean-resume scores are shared across windows and kept on disk.

_memo_score keys on what the score reads from the compaction history (the
sizes in the window before the event), so the windows of one regen share one
computation; a stored score is reused by later builds only while both
transcripts, the code and the resolver's answers are unchanged.
"""
import importlib
import json
import sys
from datetime import datetime
from pathlib import Path

import pytest

SCRIPTS = Path(__file__).resolve().parent.parent / "skills" / "token-optimizer" / "scripts"
SID = "abcd1234-1111-2222-3333-444455556666"
RECEIVER = "efab5678-1111-2222-3333-444455556666"


@pytest.fixture()
def m(monkeypatch, tmp_path):
    monkeypatch.setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", str(tmp_path / "snap"))
    monkeypatch.setenv("TOKEN_OPTIMIZER_PRICING_AS_OF", "2026-08-29")
    monkeypatch.setenv("TOKEN_OPTIMIZER_NATIVE_INDEX", "1")
    monkeypatch.setenv("TOKEN_OPTIMIZER_NATIVE_DOWNLOAD", "0")
    monkeypatch.setenv("TOKEN_OPTIMIZER_TOIDX", str(tmp_path / "no-toidx"))  # no binary: Python paths
    monkeypatch.delenv("TOKEN_OPTIMIZER_LEAN_SCORE_CACHE", raising=False)
    for key in ("CLAUDE_CODE_AUTO_COMPACT_WINDOW", "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"):
        monkeypatch.delenv(key, raising=False)
    sys.path.insert(0, str(SCRIPTS))
    for name in ("measure", "lean_resume_carry"):
        if name in sys.modules:
            del sys.modules[name]
    mod = importlib.import_module("measure")
    importlib.reload(mod)
    mod._apply_sonnet_intro_pricing()
    carry = importlib.import_module("lean_resume_carry")
    monkeypatch.setattr(
        mod, "_counted_event_utc",
        lambda ts: datetime.strptime(str(ts).replace("Z", "")[:19], "%Y-%m-%dT%H:%M:%S"))
    monkeypatch.setattr(mod, "_read_settings_json", lambda: ({}, None))
    monkeypatch.setattr(mod, "CLAUDE_DIR", tmp_path / "claude")
    yield mod, carry
    for name in ("measure", "lean_resume_carry"):
        if name in sys.modules:
            del sys.modules[name]


def _turn(ts, rid, ctx, model="claude-opus-5"):
    return json.dumps({"type": "assistant", "timestamp": ts, "requestId": rid, "message": {
        "model": model, "usage": {"input_tokens": 2, "cache_read_input_tokens": max(0, ctx - 102),
                                  "cache_creation_input_tokens": 100, "output_tokens": 10}}})


def _setup(tmp_path):
    proj = tmp_path / "claude" / "projects" / "-proj"
    proj.mkdir(parents=True, exist_ok=True)
    old = proj / (SID + ".jsonl")
    old.write_text(_turn("2026-01-01T09:50:00Z", "old1", 120000) + "\n")
    recv = proj / (RECEIVER + ".jsonl")
    injection = json.dumps({"type": "attachment", "timestamp": "2026-01-01T10:00:00Z", "attachment": {
        "type": "hook_additional_context",
        "content": "[Token Optimizer] Cold-resume lean (session abcd1234, 2026-01-01): context"}})
    recv.write_text("\n".join([injection, _turn("2026-01-01T10:00:05Z", "new1", 150000),
                               _turn("2026-01-01T10:00:10Z", "new2", 210000)]) + "\n")
    row = {"id": 1, "timestamp": "2026-01-01T10:00:00", "session_id": SID, "session_uuid": SID,
           "tokens_saved": 120000, "cost_saved_usd": 1, "model": "opus",
           "detail": "warm cache-read receiver=" + RECEIVER}
    return recv, row


def _counting(monkeypatch, carry):
    calls = []
    real = carry._score_verified_event

    def wrapped(*args, **kwargs):
        calls.append(1)
        return real(*args, **kwargs)
    monkeypatch.setattr(carry, "_score_verified_event", wrapped)
    return calls


def test_windows_with_different_histories_share_one_score(m, tmp_path, monkeypatch):
    mod, carry = m
    _recv, row = _setup(tmp_path)
    tier = mod.PRICING_TIERS[mod._load_pricing_tier()]
    want = carry._score_verified_event(row, mod, tier, [])
    calls = _counting(monkeypatch, carry)
    # Another window loaded the history from an earlier first event: it holds a
    # compaction far outside this event's 60-day window, which the score never reads.
    longer = [("2025-06-01T00:00:00", 500000)]
    assert carry._memo_score(row, mod, tier, []) == want
    assert carry._memo_score(row, mod, tier, longer) == want
    assert len(calls) == 1
    # A compaction inside the event's window is a different input.
    inside = [("2025-12-20T00:00:00", 500000)]
    assert carry._memo_score(row, mod, tier, inside) == carry._score_verified_event(row, mod, tier, inside)
    assert len(calls) == 3


def test_stored_score_is_reused_until_an_input_changes(m, tmp_path, monkeypatch):
    mod, carry = m
    recv, row = _setup(tmp_path)
    tier = mod.PRICING_TIERS[mod._load_pricing_tier()]
    first = carry._memo_score(row, mod, tier, [])
    assert first["eligible"] and first["turns"] == 2
    carry._flush_stores()
    assert (Path(mod.TRENDS_DB).parent / carry._SCORE_STORE_NAME).is_file()

    # A later build: empty in-process memo, the stored score is served.
    carry._SCORE_MEMO.clear()
    carry._STATE["store"] = None
    calls = _counting(monkeypatch, carry)
    assert carry._memo_score(row, mod, tier, []) == first
    assert calls == []

    # The resolver now answers differently (user compaction window): recomputed.
    carry._SCORE_MEMO.clear()
    monkeypatch.setenv("CLAUDE_CODE_AUTO_COMPACT_WINDOW", "300000")
    changed = carry._memo_score(row, mod, tier, [])
    assert len(calls) == 1
    assert changed["turns"] == 1 and changed["stopped_by"] == "counterfactual_compaction"
    monkeypatch.delenv("CLAUDE_CODE_AUTO_COMPACT_WINDOW")

    # The receiver transcript grew: a new key, recomputed.
    carry._SCORE_MEMO.clear()
    recv.write_text(recv.read_text() + _turn("2026-01-01T10:00:15Z", "new3", 215000) + "\n")
    grown = carry._memo_score(row, mod, tier, [])
    assert len(calls) == 2
    assert grown == carry._score_verified_event(row, mod, tier, [])


def test_store_off_switch(m, tmp_path, monkeypatch):
    mod, carry = m
    _recv, row = _setup(tmp_path)
    monkeypatch.setenv("TOKEN_OPTIMIZER_LEAN_SCORE_CACHE", "0")
    tier = mod.PRICING_TIERS[mod._load_pricing_tier()]
    carry._memo_score(row, mod, tier, [])
    carry._flush_stores()
    assert not (Path(mod.TRENDS_DB).parent / carry._SCORE_STORE_NAME).exists()
