"""Expand pointers printed by bash_compress.py retrieve the archived output.

The pointer comes from bash_compress.py (the command rewrite) and the archive
lands under the Claude Code home. A bare `measure.py expand <id>` from a fresh
shell must find it, and an unknown or malformed id must still fail cleanly.
"""

from __future__ import annotations

import os
import re
import subprocess
import sys
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"


def _env(home: Path, **extra) -> dict:
    keep = ("PATH", "SYSTEMROOT", "TMPDIR", "TEMP", "TMP", "LANG")
    env = {k: os.environ[k] for k in keep if k in os.environ}
    env.update(HOME=str(home), USERPROFILE=str(home), PYTHONIOENCODING="utf-8", **extra)
    return env


def _archive_via_bash_compress(home: Path) -> str:
    listing = home / "d"
    listing.mkdir(parents=True, exist_ok=True)
    for i in range(300):
        (listing / f"file_{i}.txt").touch()
    out = subprocess.run([sys.executable, str(SCRIPTS / "bash_compress.py"), "ls", "-la", "d"],
                         cwd=str(home), env=_env(home), capture_output=True,
                         text=True, timeout=180)
    assert out.returncode == 0, out.stderr
    return next(line.strip() for line in out.stdout.splitlines()
                if re.search(r"measure\.py .*expand [0-9a-f]{16}$", line.strip()))


def _run_pointer(home: Path, pointer: str) -> subprocess.CompletedProcess:
    argv = pointer.split()
    assert Path(argv[1]).name == "measure.py"
    return subprocess.run([sys.executable, *argv[1:]], env=_env(home),
                          capture_output=True, text=True, timeout=180)


def _measure(home: Path, *args) -> subprocess.CompletedProcess:
    return subprocess.run([sys.executable, str(SCRIPTS / "measure.py"), *args], env=_env(home),
                          capture_output=True, text=True, timeout=180)


@pytest.mark.skipif(os.name != "posix", reason="bash_compress wraps POSIX commands")
def test_claude_code_pointer_stays_unpinned_and_works(tmp_path):
    home = tmp_path / "home"
    pointer = _archive_via_bash_compress(home)
    assert "--runtime" not in pointer
    out = _run_pointer(home, pointer)
    assert out.returncode == 0, out.stderr
    assert "file_150.txt" in out.stdout


@pytest.mark.skipif(os.name != "posix", reason="bash_compress wraps POSIX commands")
def test_bare_expand_of_a_missing_id_still_reports_not_found(tmp_path):
    home = tmp_path / "home"
    _archive_via_bash_compress(home)
    out = _measure(home, "expand", "0123456789abcdef")
    assert out.returncode == 1
    assert "Tool result not found: 0123456789abcdef" in out.stderr
    # Ids are validated before any lookup.
    out = _measure(home, "expand", "../../../etc/passwd")
    assert out.returncode == 1 and "Invalid tool_use_id" in out.stderr


def test_bare_expand_is_still_a_recovery_command():
    sys.path.insert(0, str(SCRIPTS))
    import recovery_output
    from refetch_fingerprint import measure_py_path, shell_path

    bare = f"python3 {shell_path(measure_py_path())} expand 0123456789abcdef"
    assert recovery_output.is_expand_command(bare)
    assert recovery_output.is_recovery_output("Bash", {"command": bare})
