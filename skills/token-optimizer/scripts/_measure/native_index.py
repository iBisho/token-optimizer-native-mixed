"""Fork-only: native projection cache for the transcript readers of the dashboard.

The native ``toidx`` binary (source in ``native/toidx`` at the repo root)
reads a transcript once and writes, per reader "profile", a projected copy
that keeps only the records and fields that reader looks at. Projections are
keyed by path and named by the source's size and mtime, so a dashboard regen
only re-reads transcripts that changed since the last one. Lines the binary
is not certain about are copied verbatim, so every reader still makes its own
decisions and its output is identical to reading the raw file.

Profiles (see native/toidx/main.go):
  turns    sessions.parse_session_turns       (binary _raw_lines reader)
  product  transcript_product.scan            (text-mode reader)
  nudge    nudge_followthrough._rows          (text-mode reader)
  session  sessions._parse_session_jsonl      (binary _raw_lines reader)

Everything is fail-open: without the binary, with a stale projection or on
any error, readers use the raw transcript exactly as upstream does. Set
TOKEN_OPTIMIZER_NATIVE_INDEX=0 to disable, TOKEN_OPTIMIZER_TOIDX=<path> to
point at a binary elsewhere.
"""
import hashlib
import os
import subprocess
import sys
from pathlib import Path

FORMAT_VERSION = 2  # must match formatVersion in native/toidx/main.go
PROFILES = ("turns", "product", "nudge", "session", "detect")
_DISABLE_ENV = "TOKEN_OPTIMIZER_NATIVE_INDEX"
_BINARY_ENV = "TOKEN_OPTIMIZER_TOIDX"
_ATTEMPTED = set()  # (profile, key, size, mtime_ns) already sent to the binary


def enabled():
    return os.environ.get(_DISABLE_ENV, "1") != "0" and binary() is not None


_DOWNLOAD_ENV = "TOKEN_OPTIMIZER_NATIVE_DOWNLOAD"
_FOUND = {}  # memo: "binary" -> Path once found in this process
_FETCH_STARTED = set()


def _repo_root():
    return Path(__file__).resolve().parents[4]


def _asset():
    """Release asset name for this OS and CPU, e.g. toidx-linux-arm64."""
    if sys.platform == "win32":
        machine = os.environ.get("PROCESSOR_ARCHITEW6432") or os.environ.get("PROCESSOR_ARCHITECTURE", "")
        osname, ext = "windows", ".exe"
    else:
        machine = os.uname().machine  # platform.machine() can be slow; this is the same value
        osname = "darwin" if sys.platform == "darwin" else "linux" if sys.platform.startswith("linux") else None
        ext = ""
    arch = {"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}.get(machine.lower())
    return f"toidx-{osname}-{arch}{ext}" if osname and arch else None


def _executable(path):
    return path.is_file() and (sys.platform == "win32" or os.access(path, os.X_OK))


def source_digest(root=None):
    """SHA-256 over the Go sources (native/toidx: *.go, go.mod, go.sum),
    line endings normalized. The release workflow records it in the lock
    file; a downloaded binary is used only when it matches the installed
    sources, so a binary built from other code never runs."""
    src = Path(root or _repo_root()) / "native" / "toidx"
    files = sorted([p for p in src.glob("*.go")] + [src / "go.mod", src / "go.sum"], key=lambda p: p.name)
    digest = hashlib.sha256()
    for path in files:
        digest.update(path.name.encode("utf-8") + b"\0")
        digest.update(path.read_bytes().replace(b"\r\n", b"\n") + b"\0")
    return digest.hexdigest()


def _locked():
    """(release tag, sha256, asset) of this platform's binary from
    native/toidx.lock.json, when the lock matches the installed sources."""
    import json
    try:
        lock = json.loads((_repo_root() / "native" / "toidx.lock.json").read_text(encoding="utf-8"))
        asset = _asset()
        if lock["source"] != source_digest():
            return None
        return lock["tag"], lock["assets"][asset], asset
    except (OSError, ValueError, KeyError, TypeError):
        return None


def _downloaded():
    """The pinned release binary from the plugin data folder; starts a
    background download (hash-checked) when it is not there yet."""
    pinned = _locked()
    if pinned is None:
        return None
    tag, sha256, asset = pinned
    try:
        dest = _cache_root() / "bin" / tag / asset
    except Exception:
        return None
    if _executable(dest):
        _install_hook_copy(dest, pinned_source=source_digest())
        return dest
    if os.environ.get(_DOWNLOAD_ENV, "1") == "0" or dest in _FETCH_STARTED:
        return None
    _FETCH_STARTED.add(dest)
    try:
        import time
        failed = Path(str(dest) + ".failed")
        if failed.is_file() and time.time() - failed.stat().st_mtime < 86400:
            return None  # retried once a day at most
        from spawn_utils import spawn_detached
        url = f"https://github.com/{_RELEASE_REPO}/releases/download/{tag}/{asset}"
        script = Path(__file__).resolve().parents[1] / "toidx_fetch.py"
        spawn_detached([sys.executable, str(script), url, str(dest), sha256],
                       stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except Exception:
        pass
    return None


_RELEASE_REPO = "vbassov/token-optimizer-native-mixed"


def _local_binary():
    return _repo_root() / "native" / "bin" / ("toidx.exe" if sys.platform == "win32" else "toidx")


def _install_hook_copy(dest, pinned_source):
    """Windows: copy the verified release binary to native/bin/toidx.exe, where
    hooks/python-launcher.sh looks for the hook front door, with a
    "<exe>.digest" marker naming the sources it was built from (both toidx
    and _usable_local() refuse a copy whose sources have changed since)."""
    if sys.platform != "win32":
        return
    target = _local_binary()
    marker = Path(str(target) + ".digest")
    try:
        if target.is_file() and marker.is_file() and marker.read_text(encoding="utf-8").strip() == pinned_source:
            return
        if target.is_file() and not marker.is_file():
            return  # a local build: never replace it
        import shutil
        target.parent.mkdir(parents=True, exist_ok=True)
        tmp = target.with_name(f"toidx.{os.getpid()}.tmp")
        shutil.copyfile(dest, tmp)
        os.replace(tmp, target)
        marker.write_text(pinned_source + "\n", encoding="utf-8")
    except OSError:
        pass


def _usable_local():
    """A local build (no marker), or a release copy whose marker still names
    the installed Go sources."""
    local = _local_binary()
    if not _executable(local):
        return None
    marker = Path(str(local) + ".digest")
    if not marker.exists():
        return local
    try:
        return local if marker.read_text(encoding="utf-8").strip() == source_digest() else None
    except OSError:
        return None


def binary():
    """The toidx binary to run, or None (the Python paths are used).

    In order: TOKEN_OPTIMIZER_TOIDX, a local build in native/bin
    (toidx.exe / toidx, git-ignored), then the release binary pinned by
    native/toidx.lock.json, downloaded once into the plugin data folder.
    """
    override = os.environ.get(_BINARY_ENV)
    if override:
        return Path(override) if Path(override).is_file() else None
    found = _FOUND.get("binary")
    if found is not None:
        return found
    found = _usable_local() or _downloaded()
    if found is not None:
        _FOUND["binary"] = found
    return found


def _key(path):
    """Normalized path text; the binary hashes exactly this string."""
    return os.path.normcase(os.path.abspath(str(path)))


def _cache_root():
    from plugin_env import resolve_snapshot_dir
    return resolve_snapshot_dir() / "toidx"


def _projection(profile, key, st):
    digest = hashlib.sha1((profile + "\0" + key).encode("utf-8")).hexdigest()[:24]
    return _cache_root() / profile / f"v{FORMAT_VERSION}" / f"{digest}.{st.st_size}.{st.st_mtime_ns}.jsonl"


def _eligible(profile, key):
    try:
        st = os.stat(key)
    except OSError:
        return None
    if profile in ("turns", "session"):
        # Larger transcripts go through upstream's own SQLite index instead.
        from . import transcript_stream
        if st.st_size > transcript_stream.LARGE_BYTES:
            return None
    return st


def resolve(path, profile):
    """Path of a fresh projection of ``path`` for ``profile``, else None."""
    if os.environ.get(_DISABLE_ENV, "1") == "0":
        return None
    try:
        key = _key(path)
        st = _eligible(profile, key)
        if st is None:
            return None
        candidate = _projection(profile, key, st)
        return candidate if candidate.is_file() else None
    except (OSError, ValueError, UnicodeError):
        return None


def source(path, profile):
    """The file a reader should open: the projection when fresh, else ``path``."""
    found = resolve(path, profile)
    return found if found is not None else Path(path)


def raw_lines(path, profile):
    """Binary-reader profiles: open the projection, else upstream's reader."""
    from . import transcript_stream
    found = resolve(path, profile)
    if found is not None:
        try:
            return transcript_stream._raw_lines(open(found, "rb"))
        except OSError:
            pass
    return transcript_stream.open_transcript(path)


def warm_window(facade, days=30):
    """Project every transcript a dashboard regen reads, in one native call.

    Main transcripts of the window plus their subagent files, for the binary
    reader profiles. Called once at the start of a regen so the many later
    per-file parses all find a fresh projection.
    """
    try:
        if not enabled():
            return None
        mains = [Path(fp) for fp, _m, _p in facade._find_all_jsonl_files(days)]
        subs = [f for p in mains for f in (p.parent / p.stem / "subagents").glob("*.jsonl")]
        files = mains + subs
        # The native parsers build any missing projection themselves. One run
        # for all three kinds; "counted" serves the counted engine's walks
        # (parent transcripts as parents, sub-agent files as sidechains).
        from . import native_compute
        native_compute.prepare_batch(session=files, turns=files,
                                     counted=[(p, False) for p in mains] + [(s, True) for s in subs])
        return len(files)
    except Exception:
        return None


def warm(paths, profile, timeout=None):
    """Build every missing projection in one native call (parallel inside).

    Returns how many files were sent to the binary, or None when the native
    path is unavailable. Never raises.
    """
    try:
        if not enabled():
            return None
        todo = []
        for path in paths:
            key = _key(path)
            st = _eligible(profile, key)
            if st is None:
                continue
            ident = (profile, key, st.st_size, st.st_mtime_ns)
            if ident in _ATTEMPTED or _projection(profile, key, st).is_file():
                continue
            _ATTEMPTED.add(ident)
            todo.append(f"{profile}\t{key}")
        if not todo:
            return 0
        payload = "\n".join(todo).encode("utf-8")
        subprocess.run([str(binary()), "-cache", str(_cache_root())], input=payload,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                       timeout=timeout or 300, check=False,
                       creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0))
        return len(todo)
    except (OSError, ValueError, UnicodeError, subprocess.SubprocessError):
        return None


# ---------------------------------------------------------------------------
# The checkpoint's git label without spawning git (continuity._capture_git_state
# runs on every Stop; one `git` spawn costs 250-400 ms on Windows).
#
# git_head(cwd) answers what `git rev-parse HEAD --abbrev-ref HEAD` would print,
# as (branch, sha[:7]), by reading .git directly, or returns None whenever it is
# not certain, and the caller then runs git as before. "Not certain" covers: any
# GIT_* variable that moves discovery, a cwd whose real path differs, a bare repo
# or a cwd inside .git, repository extensions (reftable...), a HEAD that is a
# symlink or points outside refs/heads, an unborn or symbolic branch ref, a
# branch name another ref could shadow (tag, refs/<name>, a file in .git), a
# different filesystem on the way up, and, on POSIX, a repository owned by
# another user (git's safe.directory check). On Windows that ownership check is
# not reproduced: a repository git would refuse as "dubious ownership" still
# gets its label here.
# ---------------------------------------------------------------------------
_GIT_ENV = ("GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR",
            "GIT_DISCOVERY_ACROSS_FILESYSTEM", "GIT_OBJECT_DIRECTORY", "GIT_NAMESPACE")


def _git_ceilings():
    """GIT_CEILING_DIRECTORIES as git applies it: discovery never moves up
    into one of these. Empty or relative entries change git's rules: unsure."""
    raw = os.environ.get("GIT_CEILING_DIRECTORIES")
    if not raw:
        return set()
    out = set()
    for entry in raw.split(os.pathsep):
        if not entry or not os.path.isabs(entry):
            raise _Unsure()
        out.add(os.path.normcase(os.path.realpath(entry)))
    return out
_HEX = frozenset("0123456789abcdef")


class _Unsure(Exception):
    pass


def _git_read(path):
    try:
        with open(path, "rb") as f:
            return f.read().decode("utf-8")
    except FileNotFoundError:
        return None
    except (OSError, UnicodeError):
        raise _Unsure()


def _git_oid(text):
    text = text.strip()
    if len(text) in (40, 64) and set(text) <= _HEX:
        return text
    raise _Unsure()


def _git_is_dir(gitdir, common):
    return (os.path.isfile(os.path.join(gitdir, "HEAD"))
            and os.path.isdir(os.path.join(common, "objects"))
            and os.path.isdir(os.path.join(common, "refs")))


def _git_owned(path):
    if os.name == "nt":
        return True
    uid = os.geteuid()
    if uid == 0 and os.environ.get("SUDO_UID", "").isdigit():
        uid = int(os.environ["SUDO_UID"])
    return os.stat(path).st_uid == uid


def _git_dirs(start):
    """(gitdir, commondir) git would use from start; None when there is surely
    no repository. Raises _Unsure for anything git might see differently."""
    d = start
    dev = os.stat(d).st_dev
    ceilings = _git_ceilings()
    while True:
        dot = os.path.join(d, ".git")
        if os.path.isdir(dot):
            gitdir = dot
        elif os.path.isfile(dot):
            text = (_git_read(dot) or "").rstrip("\r\n")
            if not text.startswith("gitdir: "):
                raise _Unsure()
            gitdir = os.path.normpath(os.path.join(d, text[len("gitdir: "):]))
        else:
            if os.path.isfile(os.path.join(d, "HEAD")):
                raise _Unsure()  # a bare repository or a cwd inside .git
            parent = os.path.dirname(d)
            if parent == d or os.path.normcase(parent) in ceilings:
                return None
            if os.name != "nt" and os.stat(parent).st_dev != dev:
                raise _Unsure()
            d = parent
            continue
        common = gitdir
        rel = _git_read(os.path.join(gitdir, "commondir"))
        if rel is not None:
            common = os.path.normpath(os.path.join(gitdir, rel.rstrip("\r\n")))
        if not _git_is_dir(gitdir, common) or not (_git_owned(d) and _git_owned(gitdir)):
            raise _Unsure()
        return gitdir, common


def _git_packed(common):
    refs = {}
    for line in (_git_read(os.path.join(common, "packed-refs")) or "").splitlines():
        if line and line[0] not in "#^":
            oid, _, name = line.partition(" ")
            refs[name.rstrip("\r")] = oid
    return refs


def _git_ref_exists(gitdir, common, packed, name):
    return (os.path.lexists(os.path.join(gitdir, name)) or os.path.lexists(os.path.join(common, name))
            or name in packed)


def git_head(cwd=None):
    """(branch, short_sha) or (None, None) as git would report them, or None
    when only git can tell (see the block comment above). Never raises."""
    try:
        if any(os.environ.get(k) for k in _GIT_ENV):
            return None
        start = os.path.abspath(cwd or os.getcwd())
        if os.path.normcase(os.path.realpath(start)) != os.path.normcase(start) or not os.path.isdir(start):
            return None
        dirs = _git_dirs(start)
        if dirs is None:
            return None, None
        gitdir, common = dirs
        config = (_git_read(os.path.join(common, "config")) or "").lower()
        head_path = os.path.join(gitdir, "HEAD")
        if "[extensions" in config or "[include" in config or os.path.islink(head_path):
            return None
        head = (_git_read(head_path) or "").strip()
        if not head.startswith("ref: "):
            return "HEAD", _git_oid(head)[:7]
        ref = head[len("ref: "):].strip()
        name = ref[len("refs/heads/"):]
        if not ref.startswith("refs/heads/") or not name or name == ".invalid":
            return None
        packed = _git_packed(common)
        loose_path = os.path.join(common, *ref.split("/"))
        if os.path.islink(loose_path) or os.path.isdir(loose_path):
            return None
        loose = _git_read(loose_path)
        if loose is not None and loose.startswith("ref:"):
            return None
        oid = _git_oid(loose) if loose is not None else packed.get(ref)
        if oid is None:
            return None  # unborn branch: git prints an error, let it
        # --abbrev-ref is strict by default (core.warnAmbiguousRefs): any other
        # rule of git's ref_rev_parse_rules that resolves makes it print heads/<name>.
        for other in (name, "refs/" + name, "refs/tags/" + name, "refs/remotes/" + name,
                      "refs/remotes/" + name + "/HEAD"):
            if _git_ref_exists(gitdir, common, packed, other):
                return None
        return name, _git_oid(oid)[:7]
    except (_Unsure, OSError, ValueError, UnicodeError):
        return None
