"""Fork: the coach keeps _extract_costly_prompts per transcript state on disk."""
import importlib
import json
import sys
from pathlib import Path

import pytest

SCRIPTS = Path(__file__).resolve().parent.parent / "skills" / "token-optimizer" / "scripts"


@pytest.fixture()
def m(monkeypatch, tmp_path):
    monkeypatch.setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", str(tmp_path / "snap"))
    monkeypatch.setenv("TOKEN_OPTIMIZER_NATIVE_INDEX", "1")
    monkeypatch.setenv("TOKEN_OPTIMIZER_NATIVE_DOWNLOAD", "0")
    monkeypatch.setenv("TOKEN_OPTIMIZER_TOIDX", str(tmp_path / "no-toidx"))  # no binary: Python paths
    monkeypatch.delenv("TOKEN_OPTIMIZER_COACH_PROMPT_CACHE", raising=False)
    sys.path.insert(0, str(SCRIPTS))
    if "measure" in sys.modules:
        del sys.modules["measure"]
    mod = importlib.import_module("measure")
    importlib.reload(mod)
    from _measure import audit
    audit._COACH_PROMPTS_STATE.update(path=None, data=None)
    yield mod, audit
    if "measure" in sys.modules:
        del sys.modules["measure"]


def _lines(n):
    out = []
    for i in range(n):
        out.append(json.dumps({"type": "user", "timestamp": "2026-01-01T10:%02d:00Z" % i,
                               "message": {"role": "user", "content": "Please refactor parser number %d" % i}}))
        out.append(json.dumps({"type": "assistant", "timestamp": "2026-01-01T10:%02d:30Z" % i, "message": {
            "model": "claude-sonnet-4-5", "usage": {"input_tokens": 100 + i, "output_tokens": 50,
                                                    "cache_read_input_tokens": 1000, "cache_creation_input_tokens": 0}}}))
    return "\n".join(out) + "\n"


def test_costly_prompts_reused_per_file_state(m, tmp_path, monkeypatch):
    mod, audit = m
    from _measure import transcript_stream
    path = tmp_path / "s.jsonl"
    path.write_text(_lines(2))
    tier = mod._load_pricing_tier()
    want = mod._extract_costly_prompts(str(path), tier=tier, top_n=3)
    assert want
    assert audit._coach_costly_prompts(mod, str(path), tier, 3) == want
    assert (Path(mod.TRENDS_DB).parent / audit._COACH_PROMPTS_NAME).is_file()

    def unreadable(*_a, **_k):
        raise OSError("not read again")
    monkeypatch.setattr(transcript_stream, "open_transcript", unreadable)
    audit._COACH_PROMPTS_STATE.update(path=None, data=None)  # a later process
    assert audit._coach_costly_prompts(mod, str(path), tier, 3) == want
    # Another top_n is another key; a changed file is read again.
    assert audit._coach_costly_prompts(mod, str(path), tier, 1) == []
    path.write_text(_lines(3))
    assert audit._coach_costly_prompts(mod, str(path), tier, 3) == []
