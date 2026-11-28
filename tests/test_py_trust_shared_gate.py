"""Shared interpreter trust gate (py_trust).

A persisted interpreter path ends up in a command the host agent runs on every
tool call. The gate (ownership, writability, null bytes, Windows semantics)
rejects any interpreter that could be swapped under it.
"""

from __future__ import annotations

import os
import sys
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"


@pytest.fixture(scope="module")
def gate():
    sys.path.insert(0, str(SCRIPTS))
    import py_trust
    return py_trust


def test_trust_gate_rejects_world_writable_interpreter(gate, tmp_path):
    if os.name == "nt":
        pytest.skip("nt gate requires only a real file; writability is POSIX-only")
    f = tmp_path / "python3"
    f.write_text("#!/bin/sh\n")
    os.chmod(f, 0o777)
    assert gate.py_path_is_trusted(str(f)) is False


def test_trust_gate_rejects_null_byte_path(gate):
    # A null-byte path must be rejected (as a reason string), never raise.
    reason = gate.py_trust_reason("/usr/bin/python3\x00/tmp/evil")
    assert isinstance(reason, str) and reason


def test_trust_gate_rejects_missing_interpreter(gate, tmp_path):
    assert gate.py_path_is_trusted(str(tmp_path / "no-such-python")) is False


def test_trust_gate_accepts_owned_non_writable_interpreter(gate, tmp_path):
    f = tmp_path / "python3"
    f.write_text("#!/bin/sh\n")
    os.chmod(f, 0o755)
    os.chmod(tmp_path, 0o755)
    assert gate.py_path_is_trusted(str(f)) is True


def test_trust_gate_rejects_foreign_group_writable_dir(gate, tmp_path, monkeypatch):
    if os.name == "nt" or not hasattr(os, "geteuid"):
        pytest.skip("ownership semantics are POSIX-only")
    if os.geteuid() == 0:
        pytest.skip("root bypasses group checks")
    d = tmp_path / "bin"
    d.mkdir()
    f = d / "python3"
    f.write_text("#!/bin/sh\n")
    os.chmod(f, 0o755)
    os.chmod(d, 0o775)
    # Simulate a foreign-owned group-writable dir: chown to another uid needs
    # root, so patch stat to report a dir owned by neither root nor us while
    # keeping the real file stat.
    real_stat = os.stat
    dir_stat = real_stat(d)
    foreign_uid = 1 if os.geteuid() != 1 else 2

    def fake_stat(path, *a, **k):
        st = real_stat(path, *a, **k)
        if os.path.samestat(st, dir_stat) or str(path) == str(d):
            fields = list(st)[:10]
            fields[4] = foreign_uid  # st_uid
            return os.stat_result(tuple(fields))
        return st

    monkeypatch.setattr(gate.os, "stat", fake_stat)
    assert gate.py_path_is_trusted(str(f)) is False


def test_trust_gate_rejects_user_owned_world_writable_interpreter(gate, tmp_path):
    """A world-writable interpreter owned by a non-root user stays a swap
    vector even in a root-owned directory."""
    if os.name == "nt" or not hasattr(os, "geteuid"):
        pytest.skip("ownership semantics are POSIX-only")
    if os.geteuid() == 0:
        pytest.skip("root bypasses ownership checks")
    d = tmp_path / "bin"
    d.mkdir()
    f = d / "python3"
    f.write_text("#!/bin/sh\n")
    os.chmod(f, 0o777)
    os.chmod(d, 0o755)
    assert gate.py_path_is_trusted(str(f)) is False
