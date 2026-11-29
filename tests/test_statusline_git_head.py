#!/usr/bin/env python3
"""statusline.js reads the git branch from .git instead of spawning git.

The reader (``_gitHead`` in statusline.js, twin of native_index.git_head) must
give the same answer git would, and must decline (fall back to the git spawn)
whenever it is not certain. Each test builds a fake repository by hand under
tmp_path and runs the status line with a PATH that holds no git, so a branch in
the output proves the reader answered, and its absence proves it declined.
"""

import json
import os
import re
import shutil
import subprocess
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent
STATUSLINE = REPO / "skills" / "token-optimizer" / "scripts" / "statusline.js"
NODE = shutil.which("node")

pytestmark = pytest.mark.skipif(
    NODE is None or not STATUSLINE.exists(), reason="node or statusline.js unavailable"
)

SHA = "0123456789abcdef0123456789abcdef01234567"
_ANSI = re.compile(r"\x1b\[[0-9;]*m|\x1b\][^\x07]*\x07")


def _root(tmp_path):
    # Real path: the reader declines a cwd whose real path differs (macOS
    # /var -> /private/var, Windows 8.3 short names in TEMP).
    return Path(os.path.realpath(tmp_path))


def _write(path, text):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(text.encode("utf-8"))  # LF as written; newline= needs 3.10


def _repo(root, head="ref: refs/heads/main\n", loose=True, config="[core]\n\tbare = false\n"):
    git = root / ".git"
    (git / "objects").mkdir(parents=True)
    (git / "refs" / "heads").mkdir(parents=True)
    _write(git / "HEAD", head)
    _write(git / "config", config)
    if loose:
        _write(git / "refs" / "heads" / "main", SHA + "\n")
    return git


def _run(tmp_path, cwd, extra_env=None):
    root = _root(tmp_path)
    home = root / "home"
    home.mkdir(exist_ok=True)
    nogit = root / "empty-path"
    nogit.mkdir(exist_ok=True)
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
    for k in ("CLAUDE_CONFIG_DIR", "CLAUDE_PLUGIN_DATA", "TOKEN_OPTIMIZER_PLUGIN_DATA",
              "TOKEN_OPTIMIZER_SNAPSHOT_DIR", "COLUMNS", "TOKEN_OPTIMIZER_STATUS_BAR_SIZE"):
        env.pop(k, None)
    env.update({"HOME": str(home), "USERPROFILE": str(home), "PATH": str(nogit)})
    # Discovery never walks above the test root, whatever lies beyond it.
    env["GIT_CEILING_DIRECTORIES"] = str(root.parent)
    if extra_env:
        env.update(extra_env)
    payload = {
        "model": {"display_name": "Claude"},
        "workspace": {"current_dir": str(cwd)},
        "session_id": "git-head-test",
        "context_window": {"used_percentage": 10},
    }
    p = subprocess.run(
        [NODE, str(STATUSLINE)], input=json.dumps(payload), cwd=str(cwd),
        capture_output=True, text=True, encoding="utf-8", env=env, timeout=60,
    )
    assert p.returncode == 0, p.stderr
    return _ANSI.sub("", p.stdout)


def test_branch_from_loose_ref(tmp_path):
    root = _root(tmp_path) / "r"
    _repo(root)
    assert "(main)" in _run(tmp_path, root)


def test_branch_from_subdirectory_and_packed_refs(tmp_path):
    root = _root(tmp_path) / "r"
    git = _repo(root, loose=False)
    _write(git / "packed-refs", "# pack-refs with: peeled fully-peeled sorted\n%s refs/heads/main\n" % SHA)
    sub = root / "src" / "pkg"
    sub.mkdir(parents=True)
    assert "(main)" in _run(tmp_path, sub)


def test_linked_worktree_follows_gitdir_file(tmp_path):
    base = _root(tmp_path)
    main_git = _repo(base / "main")
    wt_git = main_git / "worktrees" / "wt"
    _write(wt_git / "HEAD", "ref: refs/heads/feature\n")
    _write(wt_git / "commondir", "../..\n")
    _write(main_git / "refs" / "heads" / "feature", SHA + "\n")
    wt = base / "wt"
    wt.mkdir()
    _write(wt / ".git", "gitdir: %s\n" % wt_git.as_posix())
    assert "(feature)" in _run(tmp_path, wt)


def test_detached_head_shows_short_sha(tmp_path):
    root = _root(tmp_path) / "r"
    _repo(root, head=SHA + "\n")
    assert "(%s)" % SHA[:7] in _run(tmp_path, root)


def test_no_repository_shows_no_branch(tmp_path):
    plain = _root(tmp_path) / "plain"
    plain.mkdir()
    out = _run(tmp_path, plain)
    assert "(" not in out.splitlines()[0]


@pytest.mark.parametrize("case", ["tag_shadows", "unborn", "extensions", "include",
                                  "git_dir_env", "bad_gitdir_file", "symbolic_ref"])
def test_unsure_cases_fall_back_to_git(tmp_path, case):
    """Every case git might answer differently is left to git (absent here)."""
    root = _root(tmp_path) / "r"
    extra = None
    if case == "tag_shadows":
        git = _repo(root)
        _write(git / "refs" / "tags" / "main", SHA + "\n")
    elif case == "unborn":
        _repo(root, loose=False)
    elif case == "extensions":
        _repo(root, config="[core]\n\trepositoryformatversion = 1\n[extensions]\n\trefstorage = reftable\n")
    elif case == "include":
        _repo(root, config="[include]\n\tpath = other.cfg\n")
    elif case == "git_dir_env":
        _repo(root)
        extra = {"GIT_DIR": str(root / ".git")}
    elif case == "bad_gitdir_file":
        root.mkdir(parents=True)
        _write(root / ".git", "not a gitdir line\n")
    elif case == "symbolic_ref":
        git = _repo(root, loose=False)
        _write(git / "refs" / "heads" / "main", "ref: refs/heads/other\n")
    out = _run(tmp_path, root, extra)
    assert "(main)" not in out and "(" not in out.splitlines()[0], out


@pytest.mark.skipif(os.name == "nt", reason="symlinks need admin rights on Windows")
def test_symlinked_head_falls_back(tmp_path):
    root = _root(tmp_path) / "r"
    git = _repo(root)
    _write(git / "HEAD.real", "ref: refs/heads/main\n")
    (git / "HEAD").unlink()
    os.symlink(git / "HEAD.real", git / "HEAD")
    assert "(main)" not in _run(tmp_path, root)
