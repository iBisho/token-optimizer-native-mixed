"""Fork: findings cache and native projection for the transcript detectors.

run_all_detectors must return exactly what running the five transcript
detectors over the raw transcript returns, whether the results come from the
cache, a projection or the plain path (detectors/__init__.py).
"""
from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

import detectors  # noqa: E402
from detectors import registry  # noqa: E402

_RETRY = [
    {"type": "assistant", "message": {"content": [{"type": "tool_use", "name": "Bash", "input": {"command": "make"}}],
                                      "usage": {"output_tokens": 10, "thinking_tokens": 90}}},
    {"type": "tool_result", "content": "error: boom", "is_error": True},
] * 4 + [
    {"type": "user", "message": {"content": [{"type": "tool_result", "content": "x" * 50},
                                             {"type": "text", "text": "please fix the build now"}]}},
    {"type": "progress", "data": {"big": "y" * 100}},
]


def _write(path, records, extra=""):
    path.write_text("".join(json.dumps(r) + "\n" for r in records) + extra, encoding="utf-8")


@pytest.fixture
def env(tmp_path, monkeypatch):
    monkeypatch.setenv("TOKEN_OPTIMIZER_NATIVE_INDEX", "1")
    monkeypatch.setenv("TOKEN_OPTIMIZER_TOIDX", str(tmp_path / "no-toidx"))
    monkeypatch.delenv("TOKEN_OPTIMIZER_DETECT_CACHE", raising=False)
    monkeypatch.setattr(detectors, "_findings_dir", lambda: tmp_path / "findings")
    calls = []

    def counted(fn):
        def run(data):
            calls.append(fn.__name__)
            return fn(data)
        run.__name__ = fn.__name__
        return run

    monkeypatch.setattr(registry, "ALL_DETECTORS", [
        {"name": d["name"], "fn": counted(d["fn"])}
        for d in registry.ALL_DETECTORS if d["name"] in detectors.TRANSCRIPT_DETECTORS])
    transcript = tmp_path / "s.jsonl"
    _write(transcript, _RETRY)
    return transcript, calls


def _strict(v):
    return json.dumps(v, sort_keys=False), repr(v)


def test_cache_hit_miss_and_invalidation(env, monkeypatch):
    transcript, calls = env
    data = {"jsonl_path": str(transcript)}
    first = registry.run_all_detectors(data)
    assert {f["name"] for f in first} == {"retry_churn", "tool_cascade", "wasteful_thinking"}
    assert len(calls) == 5 and set(data) == {"jsonl_path"}

    assert _strict(registry.run_all_detectors(data)) == _strict(first)
    assert len(calls) == 5, "unchanged transcript must be served from the cache"

    with transcript.open("a", encoding="utf-8") as f:
        f.write(json.dumps({"type": "user", "message": {"content": "another prompt here"}}) + "\n")
    registry.run_all_detectors(data)
    assert len(calls) == 10, "a changed transcript must miss"

    monkeypatch.setattr(detectors, "_CODE_DIGEST", ["other detector code"])
    registry.run_all_detectors(data)
    assert len(calls) == 15, "changed detector sources must miss"

    monkeypatch.setenv("TOKEN_OPTIMIZER_DETECT_CACHE", "0")
    registry.run_all_detectors(data)
    assert len(calls) == 20


def test_streamed_reads_cached_only_when_complete(env, monkeypatch):
    transcript, calls = env
    monkeypatch.setattr(detectors, "_PRELOAD_MAX_BYTES", 0)  # every detector streams the file
    real = detectors._read_records

    def failing(path, done=None):  # the first pass fails part way, like an OSError
        if not calls or len(calls) > 1:
            return real(path, done)
        raise OSError("gone")

    monkeypatch.setattr(detectors, "_read_records", failing)
    data = {"jsonl_path": str(transcript)}
    partial = registry.run_all_detectors(data)
    assert "retry_churn" not in {f["name"] for f in partial}
    full = registry.run_all_detectors(data)
    assert len(calls) == 10, "an incomplete run must not be stored"
    assert _strict(registry.run_all_detectors(data)) == _strict(full)
    assert len(calls) == 10


def test_projection_and_fallbacks(env, monkeypatch, tmp_path):
    transcript, calls = env
    monkeypatch.setenv("TOKEN_OPTIMIZER_DETECT_CACHE", "0")
    data = {"jsonl_path": str(transcript)}
    plain = registry.run_all_detectors(data)

    # The slim lines native/toidx/detect.go writes for _RETRY.
    slim = tmp_path / "detect.jsonl"
    _write(slim, [
        {"type": "assistant", "message": {"usage": {"output_tokens": 10, "thinking_tokens": 90},
                                          "content": [{"type": "tool_use", "name": "Bash", "input": {"command": "make"}}]}},
        {"type": "tool_result", "content": "error: boom", "is_error": True},
    ] * 4 + [{"type": "user", "message": {"content": [{"type": "text", "text": "please fix the build now"}]}}])
    monkeypatch.setattr(detectors, "_PROJECT_MIN_BYTES", 0)
    seen = []
    monkeypatch.setattr(detectors, "_projection", lambda path, st: seen.append(path) or (slim, st))
    assert _strict(registry.run_all_detectors(data)) == _strict(plain)
    assert seen and set(data) == {"jsonl_path"}

    monkeypatch.setattr(detectors, "_projection", lambda path, st: (tmp_path / "missing.jsonl", st))
    assert _strict(registry.run_all_detectors(data)) == _strict(plain)

    monkeypatch.delenv("TOKEN_OPTIMIZER_DETECT_CACHE")
    monkeypatch.setattr(detectors, "_findings_dir", lambda: 1 / 0)
    assert _strict(registry.run_all_detectors(data)) == _strict(plain)
