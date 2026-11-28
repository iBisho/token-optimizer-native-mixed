"""an unrecognised TOKEN_OPTIMIZER_RUNTIME must not be silently ignored."""

import sys
from pathlib import Path

import pytest

SCRIPTS = Path(__file__).resolve().parent.parent / "skills" / "token-optimizer" / "scripts"
sys.path.insert(0, str(SCRIPTS))

import runtime_env  # noqa: E402


@pytest.fixture(autouse=True)
def _reset_warned(monkeypatch):
    monkeypatch.setattr(runtime_env, "_WARNED_BAD_OVERRIDES", set(), raising=False)
    runtime_env.detect_runtime.cache_clear()
    yield
    runtime_env.detect_runtime.cache_clear()


@pytest.mark.parametrize("value", ["codex", "pi", "hermes"])
def test_unknown_override_warns_once_on_stderr_and_stays_claude(monkeypatch, capsys, value):
    monkeypatch.setenv("TOKEN_OPTIMIZER_RUNTIME", value)
    assert runtime_env.detect_runtime() == "claude"
    err = capsys.readouterr().err
    assert "TOKEN_OPTIMIZER_RUNTIME" in err and repr(value) in err
    assert "claude" in err  # lists the accepted values
    runtime_env.detect_runtime.cache_clear()
    assert runtime_env.detect_runtime() == "claude"
    assert capsys.readouterr().err == ""  # once per process, even past the cache


@pytest.mark.parametrize("value", ["", "  ", "claude", "CLAUDE"])
def test_valid_or_empty_override_is_silent(monkeypatch, capsys, value):
    monkeypatch.setenv("TOKEN_OPTIMIZER_RUNTIME", value)
    assert runtime_env.detect_runtime() == "claude"
    assert capsys.readouterr().err == ""
