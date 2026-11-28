"""CLAUDE_CONFIG_DIR stragglers (#198).

Every place Token Optimizer reads Claude Code's config folder must honor
CLAUDE_CONFIG_DIR. Each test here pins one site that used to hardcode the
default home.
"""

from __future__ import annotations

import json
import os
import subprocess
import sys
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"
FLEET_SCRIPTS = REPO / "skills" / "fleet-auditor" / "scripts"

_STRIP = ("CLAUDE_CONFIG_DIR", "TO_EXTERNAL_MEMORY", "TO_EXTERNAL_MEMORY_MARKER",
          "TOKEN_OPTIMIZER_SNAPSHOT_DIR", "CLAUDE_PLUGIN_DATA",
          "TOKEN_OPTIMIZER_PLUGIN_DATA", "TOKEN_OPTIMIZER_RUNTIME", "PYTHONPATH")


@pytest.fixture
def homes(tmp_path):
    """A fake HOME plus a Claude config dir OUTSIDE it."""
    home = tmp_path / "home"
    (home / ".claude").mkdir(parents=True)
    config = tmp_path / "relocated-claude"
    config.mkdir()
    return home, config


def _env(home: Path, config: Path | None) -> dict:
    env = {k: v for k, v in os.environ.items() if k not in _STRIP}
    env.update(HOME=str(home), USERPROFILE=str(home), TOKEN_OPTIMIZER_RUNTIME="claude")
    if config is not None:
        env["CLAUDE_CONFIG_DIR"] = str(config)
    return env


def _run_py(code: str, env: dict, path: Path = SCRIPTS) -> str:
    out = subprocess.run([sys.executable, "-c", code], cwd=str(path), env=env,
                         capture_output=True, text=True, timeout=180)
    assert out.returncode == 0, out.stderr
    return out.stdout.strip().splitlines()[-1]


# --------------------------------------------------------- cache_instability

def test_cache_instability_state_dir_honors_claude_config_dir(homes):
    home, config = homes
    got = _run_py(
        "import sys; sys.path.insert(0, '.');"
        "from detectors import cache_instability as ci; print(ci._state_dir())",
        _env(home, config))
    assert Path(got) == config.resolve() / "token-optimizer" / "data"


def test_cache_instability_state_dir_default_unchanged(homes):
    home, _ = homes
    got = _run_py(
        "import sys; sys.path.insert(0, '.');"
        "from detectors import cache_instability as ci; print(ci._state_dir())",
        _env(home, None))
    assert Path(got).resolve() == (home / ".claude" / "token-optimizer" / "data").resolve()


def test_cache_instability_scans_relocated_processes_dir(homes, tmp_path):
    home, config = homes
    got = _run_py(
        "import sys, json; sys.path.insert(0, '.');"
        "from detectors import cache_instability as ci;"
        f"print(json.dumps([str(p) for p in ci._process_prefix_dirs({str(tmp_path)!r})]))",
        _env(home, config))
    dirs = [Path(p) for p in json.loads(got)]
    assert config.resolve() / "processes" in dirs
    assert home / ".claude" / "processes" in dirs  # default still scanned


# ----------------------------------------------------------------- measure.py

def test_durable_memory_marker_read_from_claude_config_dir(homes):
    home, config = homes
    (config / "durable-memory.json").write_text("{}", encoding="utf-8")
    got = _run_py("import measure; print(measure._external_memory_present())",
                  _env(home, config))
    assert got == "True"


def test_durable_memory_marker_in_stale_default_is_ignored(homes):
    home, config = homes
    (home / ".claude" / "durable-memory.json").write_text("{}", encoding="utf-8")
    got = _run_py("import measure; print(measure._external_memory_present())",
                  _env(home, config))
    assert got == "False"


def test_claude_bin_resolvers_check_relocated_local_install(homes):
    home, config = homes
    binary = config / "local" / "claude"
    binary.parent.mkdir()
    binary.write_text("#!/bin/sh\n", encoding="utf-8")
    binary.chmod(0o755)
    got = _run_py(
        "import measure, shutil, json; shutil.which = lambda *a, **k: None;"
        "print(json.dumps([measure._keepwarm_resolve_claude_bin(),"
        " measure._resolve_runtime_bin('claude')]))",
        _env(home, config))
    expected = str(config.resolve() / "local" / "claude")
    assert json.loads(got) == [expected, expected]


def test_statusline_snippet_points_at_relocated_runtime_dir(homes):
    home, config = homes
    got = _run_py(
        "import measure, json;"
        "measure._read_settings_for_write = lambda **k: ({'statusLine': {'command': 'mine'}}, True);"
        "measure._is_quality_bar_installed = lambda s: {'hook': True, 'statusline': False};"
        "measure._is_plugin_installed = lambda: False;"
        "measure._is_running_from_plugin_cache = lambda: False;"
        "import io, contextlib; buf = io.StringIO();"
        "ctx = contextlib.redirect_stdout(buf); ctx.__enter__();"
        "measure.setup_quality_bar(dry_run=True); ctx.__exit__(None, None, None);"
        "print(json.dumps(buf.getvalue()))",
        _env(home, config))
    text = json.loads(got)
    qline = next(line for line in text.splitlines() if "const qFile" in line)
    assert json.dumps(config.resolve().as_posix()) in qline, qline
    assert "'.claude'" not in qline, qline


# ---------------------------------------------------------------- fleet-auditor

def test_fleet_shared_claude_dir_honors_claude_config_dir(homes):
    home, config = homes
    # Standalone (no Token Optimizer runtime_env on the path) and plugin layout.
    standalone = _run_py("import sys; sys.path.insert(0, '.'); import shared; print(shared.CLAUDE_DIR)",
                         _env(home, config), path=FLEET_SCRIPTS)
    assert Path(standalone) == config.resolve()
    plugin = _run_py(f"import sys; sys.path[:0] = ['.', {str(SCRIPTS)!r}]; import shared;"
                     " print(shared.CLAUDE_DIR)", _env(home, config), path=FLEET_SCRIPTS)
    assert Path(plugin) == config.resolve()


def test_fleet_shared_claude_dir_default_unchanged(homes):
    home, _ = homes
    got = _run_py("import sys; sys.path.insert(0, '.'); import shared; print(shared.CLAUDE_DIR)",
                  _env(home, None), path=FLEET_SCRIPTS)
    assert Path(got) == home / ".claude"


# ------------------------------------------------- trends platform backfill

_BACKFILL = r"""
import json, sys, measure
conn = measure._init_trends_db()
for path in json.loads(sys.argv[1]):
    conn.execute("INSERT INTO session_log (date, jsonl_path, platform) VALUES ('2026-01-01', ?, NULL)", (path,))
conn.commit(); conn.close()
results = []
for _ in range(2):  # the backfill runs on every open; the second must change nothing
    conn = measure._init_trends_db()
    results.append(dict(conn.execute("SELECT jsonl_path, platform FROM session_log").fetchall()))
    conn.close()
print(json.dumps(results))
"""


def test_platform_backfill_tags_relocated_claude_config_rows(tmp_path):
    home = tmp_path / "home"
    (home / ".claude").mkdir(parents=True)
    config = tmp_path / "my_cfg"  # '_' is a LIKE wildcard: must be matched literally
    config.mkdir()
    cfg = config.resolve()
    rows = {
        str(cfg / "projects" / "-repo" / "s1.jsonl"): "claude",
        str(home / ".claude" / "projects" / "-repo" / "s2.jsonl"): "claude",
        str(tmp_path / "myXcfg" / "projects" / "-repo" / "s3.jsonl"): None,
        str(cfg / "projectsX" / "s4.jsonl"): None,
        str(tmp_path / "elsewhere" / "s5.jsonl"): None,
    }
    env = _env(home, config)
    out = subprocess.run([sys.executable, "-c", _BACKFILL, json.dumps(list(rows))], cwd=str(SCRIPTS),
                         env=env, capture_output=True, text=True, timeout=180)
    assert out.returncode == 0, out.stderr
    first, second = json.loads(out.stdout.strip().splitlines()[-1])
    assert first == rows
    assert second == rows


def test_platform_backfill_tags_rows_written_on_windows(tmp_path):
    """Rows collected on Windows store backslash paths. The backfill folds
    them to '/', so they are tagged like POSIX rows on every OS (before
    5.13.59 the forward-slash patterns left them NULL)."""
    home = tmp_path / "home"
    (home / ".claude").mkdir(parents=True)
    rows = {
        r"C:\Users\me\.claude\projects\-repo\s1.jsonl": "claude",
        r"C:\Users\me\elsewhere\s2.jsonl": None,
        r"C:\Users\me\.claude\projectsX\s3.jsonl": None,
    }
    out = subprocess.run([sys.executable, "-c", _BACKFILL, json.dumps(list(rows))], cwd=str(SCRIPTS),
                         env=_env(home, None), capture_output=True, text=True, timeout=180)
    assert out.returncode == 0, out.stderr
    first, second = json.loads(out.stdout.strip().splitlines()[-1])
    assert first == rows
    assert second == rows
