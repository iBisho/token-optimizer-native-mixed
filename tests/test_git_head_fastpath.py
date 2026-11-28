"""Fork: native_index.git_head reads .git instead of spawning git.

It must print what `git rev-parse HEAD --abbrev-ref HEAD` prints, or return
None (the caller then runs git). Each case builds a real repository and
compares against git itself; the cases that must take the fast path assert
that it did.
"""
from __future__ import annotations

import importlib
import os
import subprocess
import sys
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

measure = importlib.import_module("measure")
from _measure import native_index  # noqa: E402

GIT = ["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
       "-c", "core.autocrlf=false"]


@pytest.fixture
def base(tmp_path, monkeypatch):
    for k in native_index._GIT_ENV:
        monkeypatch.delenv(k, raising=False)
    home = tmp_path / "home"
    home.mkdir()
    monkeypatch.setenv("GIT_CONFIG_NOSYSTEM", "1")
    monkeypatch.setenv("GIT_CONFIG_GLOBAL", str(home / "gitconfig"))
    monkeypatch.setenv("HOME", str(home))
    # Long form: Windows runners put TEMP under an 8.3 short name, which
    # git_head (rightly) leaves to git.
    return tmp_path.resolve()


def git(cwd, *args):
    return subprocess.run([*GIT, *args], cwd=str(cwd), capture_output=True, check=True).stdout.decode("utf-8").strip()


def git_says(cwd):
    r = subprocess.run(["git", "rev-parse", "HEAD", "--abbrev-ref", "HEAD"], cwd=str(cwd), capture_output=True)
    out = r.stdout.decode("utf-8").splitlines()
    if r.returncode != 0 or len(out) < 2:
        return None, None
    return out[1].strip() or None, out[0].strip()[:7] or None


def make_repo(base, branch="main", commit=True):
    repo = base / "repo"
    repo.mkdir()
    git(repo, "init", "-q", "-b", branch)
    if commit:
        (repo / "a.txt").write_text("x")
        git(repo, "add", "a.txt")
        git(repo, "commit", "-q", "-m", "init")
    return repo


def fast(cwd):
    got = native_index.git_head(str(cwd))
    assert got is not None, "expected the fast path"
    assert got == git_says(cwd)
    assert measure._capture_git_state(cwd=str(cwd)) == got
    return got


def deferred(cwd):
    assert native_index.git_head(str(cwd)) is None, "expected a fallback to git"
    assert measure._capture_git_state(cwd=str(cwd)) == git_says(cwd)


def test_branch(base):
    repo = make_repo(base)
    assert fast(repo)[0] == "main"
    sub = repo / "a" / "b"
    sub.mkdir(parents=True)
    fast(sub)


def test_unicode_and_nested_branch_name(base):
    fast(make_repo(base, branch="פיצר/login"))


def test_packed_refs(base):
    repo = make_repo(base)
    git(repo, "pack-refs", "--all")
    assert not (repo / ".git" / "refs" / "heads" / "main").exists()
    fast(repo)


def test_detached_head(base):
    repo = make_repo(base)
    git(repo, "checkout", "-q", "--detach")
    assert fast(repo)[0] == "HEAD"


def test_linked_worktree(base):
    repo = make_repo(base)
    wt = base / "wt"
    git(repo, "worktree", "add", "-q", "-b", "feature", str(wt))
    assert fast(wt)[0] == "feature"
    fast(repo)


@pytest.mark.parametrize("shadow", [("tag", "main"), ("update-ref", "refs/remotes/main")])
def test_ambiguous_name_defers(base, shadow):
    repo = make_repo(base)
    if shadow[0] == "tag":
        git(repo, "tag", "main")
    else:
        git(repo, "update-ref", shadow[1], "HEAD")
    deferred(repo)


def test_unborn_branch_defers(base):
    deferred(make_repo(base, commit=False))
    assert measure._capture_git_state(cwd=str(base / "repo")) == (None, None)


def test_not_a_repository(base, monkeypatch):
    plain = base / "plain"
    plain.mkdir()
    # Stop the walk at the test dir (on Windows runners TEMP is under the real home).
    monkeypatch.setenv("GIT_CEILING_DIRECTORIES", str(base))
    assert native_index.git_head(str(plain)) == (None, None) == git_says(plain)


def test_git_env_defers(base, monkeypatch):
    repo = make_repo(base)
    monkeypatch.setenv("GIT_DIR", str(repo / ".git"))
    assert native_index.git_head(str(repo)) is None


def test_cwd_inside_git_dir_defers(base):
    repo = make_repo(base)
    deferred(repo / ".git" / "refs")


@pytest.mark.skipif(os.name == "nt", reason="symlinks need privileges on Windows")
def test_symlinked_cwd_defers(base):
    repo = make_repo(base)
    link = base / "link"
    link.symlink_to(repo, target_is_directory=True)
    deferred(link)
