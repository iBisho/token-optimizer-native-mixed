#!/usr/bin/env python3
"""Regression tests for the WSL-root /mnt/ opt-in in runtime_env.

Under WSL-root, ``$HOME=/root``, so a legit home override such as
``/mnt/c/Users/<you>/...`` is REJECTED by the strict under-``$HOME`` safe-home
guard. ``_safe_home_from_env`` therefore has a ``/mnt/`` opt-in gated on ACTUAL
WSL detection (``/proc/version`` / ``/proc/sys/kernel/osrelease`` contain
``microsoft`` / ``WSL``). Native-Linux ``/mnt`` mounts stay on the strict path.

These cases are covered:

- WSL + ``/mnt`` value accepted (no "rejected" warning).
- non-WSL ``/mnt`` rejected (strict guard, warning).
- ``/mnt`` symlink rejected.
- ``/etc`` rejected.
- normal under-``$HOME`` value still accepted (strict path unchanged).
"""

import sys
from pathlib import Path

import pytest

pytestmark = pytest.mark.skipif(
    sys.platform == "win32",
    reason="POSIX-only WSL /mnt path and symlink semantics",
)

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"
sys.path.insert(0, str(SCRIPTS))

import runtime_env  # noqa: E402

_VAR = "TOKEN_OPTIMIZER_TEST_HOME"


@pytest.fixture(autouse=True)
def _isolated(monkeypatch):
    monkeypatch.delenv(_VAR, raising=False)
    # Fresh warn-once registry: every case asserts on its own warning.
    monkeypatch.setattr(sys, runtime_env._WARN_REGISTRY_ATTR, set(), raising=False)


def _wsl(monkeypatch, on):
    monkeypatch.setattr(runtime_env, "_is_wsl_context", lambda: bool(on))


def _mkdir(base: Path, rel: str) -> Path:
    p = base / rel
    p.mkdir(parents=True, exist_ok=True)
    return p


def _resolve(monkeypatch, capsys, value, fallback, mnt_root):
    monkeypatch.setenv(_VAR, str(value))
    result = runtime_env._safe_home_from_env(_VAR, fallback, mnt_root=mnt_root)
    return result, capsys.readouterr().err.lower()


def test_wsl_mnt_value_accepted_no_warning(tmp_path, monkeypatch, capsys):
    mnt = _mkdir(tmp_path, "mnt")
    target = _mkdir(mnt, "c/Users/asaf/.claude-alt")
    _wsl(monkeypatch, True)
    result, err = _resolve(monkeypatch, capsys, target, tmp_path / "fallback", mnt)
    assert result == target.resolve(strict=False)
    assert "rejected" not in err


def test_non_wsl_mnt_rejected_with_warning(tmp_path, monkeypatch, capsys):
    mnt = _mkdir(tmp_path, "mnt")
    target = _mkdir(mnt, "c/Users/asaf/.claude-alt")
    home = _mkdir(tmp_path, "home")  # keep the simulated mount outside HOME
    monkeypatch.setattr(Path, "home", classmethod(lambda cls: home))
    _wsl(monkeypatch, False)
    fallback = home / ".fallback"
    result, err = _resolve(monkeypatch, capsys, target, fallback, mnt)
    assert result == fallback
    assert "rejected" in err


def test_non_wsl_mnt_helper_returns_none(tmp_path, monkeypatch):
    mnt = _mkdir(tmp_path, "mnt")
    target = _mkdir(mnt, "c/Users/asaf/.claude-alt")
    _wsl(monkeypatch, False)
    assert runtime_env._wsl_mnt_safe_home(target, mnt_root=mnt) is None


def test_wsl_mnt_symlink_rejected(tmp_path, monkeypatch, capsys):
    mnt = _mkdir(tmp_path, "mnt")
    real = _mkdir(mnt, "c/Users/asaf/.claude-alt")
    link = mnt / "c" / "Users" / "asaf" / ".claude-link"
    link.symlink_to(real)
    home = _mkdir(tmp_path, "home")
    monkeypatch.setattr(Path, "home", classmethod(lambda cls: home))
    _wsl(monkeypatch, True)
    fallback = home / ".fallback"
    result, err = _resolve(monkeypatch, capsys, link, fallback, mnt)
    assert result == fallback
    assert "rejected" in err


def test_wsl_etc_rejected(tmp_path, monkeypatch, capsys):
    _wsl(monkeypatch, True)
    fallback = tmp_path / "fallback"
    result, err = _resolve(monkeypatch, capsys, "/etc", fallback, Path("/mnt"))
    assert result == fallback
    assert "rejected" in err


def test_under_home_value_accepted(tmp_path, monkeypatch, capsys):
    home = _mkdir(tmp_path, "home")
    monkeypatch.setattr(Path, "home", classmethod(lambda cls: home))
    target = _mkdir(home, ".claude-test-under-home")
    _wsl(monkeypatch, False)
    result, err = _resolve(monkeypatch, capsys, target, home / ".fallback", Path("/mnt"))
    assert result == target.resolve(strict=False)
    assert "rejected" not in err
