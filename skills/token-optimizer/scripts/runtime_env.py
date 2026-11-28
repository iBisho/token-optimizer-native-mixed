"""Runtime home detection for Claude Code.

This fork supports Claude Code only, so the runtime is always ``"claude"``:

- ``detect_runtime()`` returns ``"claude"``. ``TOKEN_OPTIMIZER_RUNTIME=claude``
  is accepted; any other value is reported once on stderr and ignored.
- Cowork and Claude Code cloud (claude.ai/code, ``claude --cloud``) are NOT
  separate runtimes: both run the same Claude Code engine in a VM, so
  ``detect_runtime()`` still returns ``"claude"`` in either. ``remote_host()``
  is a REFINEMENT signal exposed alongside it and resolves to ``"cloud"``,
  ``"cowork"``, ``"remote"`` (hosted VM of unknown kind) or ``""`` (local).
  ``is_claude_code_cloud()`` and ``is_cowork()`` are its two booleans. Cloud
  needs positive evidence (``CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE=cloud_*``,
  ``CLAUDE_CODE_REMOTE_SESSION_ID``, the cloud kit's runner, or the
  ``TOKEN_OPTIMIZER_REMOTE_HOST`` pin); a bare ``CLAUDE_CODE_REMOTE=true`` is
  "remote". ``CLAUDE_CODE_CONTAINER_ID`` and a ``/plugins/synced/`` plugin root
  appear in the cloud VM too, so they mean Cowork only when no cloud evidence
  is present. ``AI_AGENT`` is deliberately NOT a signal: native Claude Code
  also sets ``AI_AGENT=claude-code_*_harness``, so the harness marker is
  ambiguous and would false-positive on the local CLI.
"""

from __future__ import annotations

import functools
import json
import os
import re
import shlex
import sys
from pathlib import Path

def shell_path(path) -> str:
    """``path`` quoted so it pastes into Bash, Git Bash, PowerShell and cmd.exe.

    One implementation (``refetch_fingerprint.shell_path``) serves every printed
    command, so the hints cannot drift from what ``recovery_output`` recognises.
    """
    try:
        from refetch_fingerprint import shell_path as _shell_path
    except ImportError:  # sibling module missing: the POSIX rules are still right
        return shlex.quote(str(path))
    return _shell_path(str(path))


def hint_python() -> str:
    """Interpreter name for printed commands: ``python`` on Windows, ``python3`` elsewhere."""
    try:
        from refetch_fingerprint import hint_python as _hint_python
    except ImportError:
        return "python3"
    return _hint_python()


def _windows_hints() -> bool:
    try:
        from refetch_fingerprint import _windows_hints as _wh
    except ImportError:
        return False
    return _wh()


def measure_cli(*args: str) -> str:
    """Pasteable command that runs the sibling ``measure.py`` from any directory.

    The resolved, shell-quoted script path. A bare ``python3 measure.py`` only
    works from inside the scripts directory, which is where nobody is. On Windows
    the interpreter is ``python`` and the path uses forward slashes and double
    quotes (see ``shell_path``): a backslash path in single quotes works in Git
    Bash only, and ``python3`` exists there only as a Store alias.
    """
    parts = [hint_python(), shell_path(Path(__file__).resolve().parent / "measure.py")]
    parts.extend(args)
    return " ".join(parts)


def runtime_cli(runtime: str, *args: str) -> str:
    """``measure_cli`` pinned to a runtime.

    macOS/Linux: the ``TOKEN_OPTIMIZER_RUNTIME=NAME python3 ...`` prefix. That is
    Bash syntax; cmd.exe and PowerShell reject it, so on Windows the same choice
    is a leading ``--runtime NAME`` flag of measure.py (``consume_runtime_flag``).
    """
    script = shell_path(Path(__file__).resolve().parent / "measure.py")
    if _windows_hints():
        parts = [hint_python(), script, "--runtime", runtime]
    else:
        parts = [f"TOKEN_OPTIMIZER_RUNTIME={runtime}", hint_python(), script]
    parts.extend(args)
    return " ".join(parts)


_ENV_PREFIXED_BARE_HINT = re.compile(r"TOKEN_OPTIMIZER_RUNTIME=(\w+) python3 measure\.py")


def with_measure_cli(text: str) -> str:
    """Swap the bare ``python3 measure.py`` prefix in a hint for ``measure_cli()``.

    ``TOKEN_OPTIMIZER_RUNTIME=X python3 measure.py`` goes through ``runtime_cli``.
    """
    text = _ENV_PREFIXED_BARE_HINT.sub(lambda m: runtime_cli(m.group(1)), text)
    return text.replace("python3 measure.py", measure_cli())


def consume_runtime_flag(argv: list, environ) -> list:
    """Apply a LEADING ``--runtime NAME`` to ``environ`` and return argv without it.

    The cross-shell spelling of ``TOKEN_OPTIMIZER_RUNTIME=NAME``. Only the first
    argument after the script counts, so it can never swallow a subcommand's own
    ``--runtime``. Runtime names are validated by ``detect_runtime`` as usual.
    """
    if len(argv) >= 3 and argv[1] == "--runtime" and argv[2] and not argv[2].startswith("-"):
        environ["TOKEN_OPTIMIZER_RUNTIME"] = argv[2]
        return [argv[0], *argv[3:]]
    return list(argv)


_RUNTIME_OVERRIDE = "TOKEN_OPTIMIZER_RUNTIME"
_RUNTIME_CLAUDE = "claude"
_VALID_RUNTIMES = frozenset({_RUNTIME_CLAUDE})
# Unrecognised TOKEN_OPTIMIZER_RUNTIME values already reported by this process.
_WARNED_BAD_OVERRIDES: set = set()


def _warn_bad_override(value: str) -> None:
    """Say once per process that an override value was not honoured."""
    if value in _WARNED_BAD_OVERRIDES:
        return
    _WARNED_BAD_OVERRIDES.add(value)
    # The value comes from the environment: cap what is echoed, and repr keeps
    # control characters from turning the line into several.
    shown = value if len(value) <= 40 else value[:40]
    try:
        sys.stderr.write(
            f"[Token Optimizer] ignoring {_RUNTIME_OVERRIDE}={shown!r}: accepted values are "
            f"{', '.join(sorted(_VALID_RUNTIMES))}; this build supports Claude Code only.\n"
        )
    except Exception:
        pass


_CLAUDE_PLUGIN_ENVS = ("CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA")
# Hosted-VM markers (Claude Code cloud and Claude Cowork). Both are Claude Code
# running in a VM, so these REFINE the claude runtime (via remote_host()) rather
# than name a new one.
#   - CLAUDE_CODE_REMOTE=true: the ONLY DOCUMENTED cloud-vs-desktop signal
#     (code.claude.com/docs/en/hooks.md: "$CLAUDE_CODE_REMOTE is set to 'true'
#     in cloud, unset locally"; docs-grounding.md §3). On its own it says only
#     "a hosted VM", so it resolves to "remote": neither Cowork nor cloud.
#   - CLAUDE_CODE_CONTAINER_ID: set inside Cowork VMs AND the Claude Code cloud
#     VM (live probe 2026-10-19), so it means Cowork only when no cloud
#     evidence (session id, cloud environment type, kit) is present.
#   - CLAUDE_PLUGIN_ROOT under /plugins/synced/: Cowork plugins arrive via the
#     org admin console account-sync, landing under a synced-plugin path. The
#     cloud VM has the same synced dir, so this is a Cowork hint only when no
#     cloud evidence is present.
#   - AI_AGENT is deliberately NOT consulted: native Claude Code (local CLI) also
#     sets AI_AGENT=claude-code_<version>_harness, so the "_harness" marker is
#     ambiguous between Cowork and desktop. Treating it as a Cowork signal caused
#     is_cowork() false-positives on every native hook subprocess (which inherits
#     AI_AGENT). See test_is_cowork_native_ai_agent_harness_is_not_cowork.
_COWORK_REMOTE_ENV = "CLAUDE_CODE_REMOTE"
_COWORK_CONTAINER_ENV = "CLAUDE_CODE_CONTAINER_ID"
_COWORK_SYNCED_PLUGIN_MARKER = "/plugins/synced/"
# Claude Code cloud (claude.ai/code web sessions, `claude --cloud`, routines).
# Live probes on 2026-10-19 showed the Anthropic-hosted VM exports
# CLAUDE_CODE_REMOTE=true, CLAUDE_CODE_REMOTE_SESSION_ID=cse_<id>,
# CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE=cloud_default AND CLAUDE_CODE_CONTAINER_ID,
# and carries an (empty, for now) ~/.claude/plugins/synced/<org>_<account>/ dir
# where account plugin sync will deliver plugins. So neither
# CLAUDE_CODE_CONTAINER_ID nor a /plugins/synced/ plugin root is Cowork-only:
# they count as Cowork only after every cloud signal has been checked. The
# resolution order is:
#   1. TOKEN_OPTIMIZER_REMOTE_HOST=cloud|cowork|local  (explicit pin, wins)
#   2. CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE: "cloud*" -> cloud, "*cowork*" ->
#      cowork, any other value -> no signal (fall through)
#   3. TOKEN_OPTIMIZER_CLOUD_KIT_VERSION non-blank      -> cloud (exported by
#      the cloud kit's runner, only when CLAUDE_CODE_REMOTE=true)
#   4. CLAUDE_CODE_REMOTE_SESSION_ID non-blank         -> cloud
#   5. synced plugin root (/plugins/synced/)           -> cowork
#   6. CLAUDE_CODE_CONTAINER_ID non-blank              -> cowork
#      (5 and 6 are only reached with no cloud evidence above: the cloud VM
#      carries both, but always with the session id and environment type)
#   7. CLAUDE_CODE_REMOTE truthy, nothing else         -> "remote" (a hosted
#      VM of unknown kind: no Cowork caveats, no cloud lean profile)
#   8. otherwise                                        -> "" (local)
_CLOUD_SESSION_ID_ENV = "CLAUDE_CODE_REMOTE_SESSION_ID"
_CLOUD_KIT_ENV = "TOKEN_OPTIMIZER_CLOUD_KIT_VERSION"
_REMOTE_HOST_OVERRIDE_ENV = "TOKEN_OPTIMIZER_REMOTE_HOST"
_REMOTE_ENV_TYPE_ENV = "CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE"
REMOTE_HOST_CLOUD = "cloud"
REMOTE_HOST_COWORK = "cowork"
# A hosted VM that says only CLAUDE_CODE_REMOTE=true: remote, kind unknown.
REMOTE_HOST_UNKNOWN = "remote"
# Claude Code's own process-env signals.
_CLAUDE_CODE_ENVS = ("CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID")
# Claude Code's official config-dir override. When set, Claude stores
# projects/, settings.json, etc. under this directory instead of ~/.claude.
_CLAUDE_CONFIG_DIR_ENV = "CLAUDE_CONFIG_DIR"

# Warnings printed at most once per process. Dedup by exact message text.
#
# The registry lives on ``sys`` — a guaranteed process-singleton — rather than a
# module global, because on Windows this module can be imported under two
# distinct identities (measure.py inserts scripts/ onto sys.path, and case- or
# separator-normalized path variants resolve to separate module objects). Two
# module objects mean two module-level sets, so a module global deduped the
# warning per-copy and it still printed twice. Anchoring the set on ``sys``
# makes every copy share one registry. (assafbem, native-Windows.)
_WARN_REGISTRY_ATTR = "_token_optimizer_warned_messages"


def _warned_registry() -> set:
    """Return the process-singleton set of already-emitted warning messages.

    Anchored on ``sys`` so every imported copy of this module (see the Windows
    dual-identity note above) resolves to the same set. Also the reset/snapshot
    seam tests use to isolate per-call dedup assertions.
    """
    registry = getattr(sys, _WARN_REGISTRY_ATTR, None)
    if registry is None:
        registry = set()
        setattr(sys, _WARN_REGISTRY_ATTR, registry)
    return registry


def __getattr__(name):
    """Lazily expose ``_warned_messages`` as the process-singleton registry.

    Callers/tests reference ``runtime_env._warned_messages`` to snapshot/reset
    warning dedup. Resolving it through the module ``__getattr__`` (PEP 562)
    returns the same set ``_warn_once`` mutates, while keeping import
    side-effect-free: the ``sys`` registry is created on first warning or first
    access, never merely by importing this module (strict POSIX invariance).
    """
    if name == "_warned_messages":
        return _warned_registry()
    raise AttributeError(f"module {__name__!r} has no attribute {name!r}")


def _warn_once(msg: str) -> None:
    """Print ``msg`` to stderr the first time it is seen this process."""
    registry = _warned_registry()
    if msg in registry:
        return
    registry.add(msg)
    print(msg, file=sys.stderr)


def _safe_home() -> Path:
    """``Path.home()`` that never raises.

    ``Path.home()`` raises RuntimeError when it cannot resolve a home directory
    -- a Windows subprocess launched with no USERPROFILE, a stripped
    container/CI env. A hook must DEGRADE, not crash, so fall back to the
    platform home env vars and finally a temp dir. Real Claude Code sessions
    always have a home; this only bites stripped envs, where any writable dir
    keeps the hook alive instead of raising through claude_home()/runtime_home().
    """
    try:
        return Path.home()
    except (RuntimeError, OSError):
        for key in ("USERPROFILE", "HOME"):
            val = os.environ.get(key, "").strip()
            if val:
                return Path(val)
        drive = os.environ.get("HOMEDRIVE", "").strip()
        tail = os.environ.get("HOMEPATH", "").strip()
        if drive and tail:
            return Path(drive + tail)
        return Path(os.environ.get("TEMP") or os.environ.get("TMP") or "/tmp")


def _home_root() -> Path:
    """Return the resolved user home used for env-path confinement."""
    return _safe_home().resolve(strict=False)


def _is_safe_home_dir(path: Path) -> bool:
    """True when path is a non-symlink directory under the user's home."""
    try:
        if not path.is_absolute():
            return False
        resolved = path.resolve(strict=False)
        home = _home_root()
        if resolved == home or not resolved.is_relative_to(home):
            return False
        if path.exists():
            return path.is_dir() and not path.is_symlink()
        return False
    except (OSError, ValueError):
        return False


def _truthy_env(env_var: str) -> bool:
    """Parse a truthy env var (1/true/yes/on, case-insensitive). Mirrors the
    _keepwarm_llm_ping_disabled() parser style in measure.py without importing
    it (keeps runtime_env dependency-light)."""
    val = os.environ.get(env_var)
    return isinstance(val, str) and val.strip().lower() in ("1", "true", "yes", "on")


def _is_wsl_context() -> bool:
    """True when this process is running inside Windows Subsystem for Linux.

    Reads ``/proc/version`` and ``/proc/sys/kernel/osrelease`` and looks for
    the ``microsoft`` / ``WSL`` markers the WSL kernel emits. Never raises.
    Gates the WSL ``/mnt/`` opt-in so native-Linux ``/mnt`` mounts stay on the
    strict safe-home path.
    """
    if not sys.platform.startswith("linux"):
        return False
    for probe in ("/proc/version", "/proc/sys/kernel/osrelease"):
        try:
            with open(probe, "r", encoding="utf-8", errors="replace") as fh:
                text = fh.read()
        except OSError:
            continue
        low = text.lower()
        if "microsoft" in low or "wsl" in low:
            return True
    return False


def _wsl_mnt_safe_home(candidate: Path, *, mnt_root: Path | None = None) -> Path | None:
    """Return ``candidate`` resolved if it passes the WSL ``/mnt/`` opt-in.

    A home env var value that FAILS the strict under-``$HOME`` guard is still
    accepted when ALL of: we run inside WSL, the path is absolute, it resolves
    under ``/mnt/``, it is not a symlink, and it exists as a directory.
    ``mnt_root`` is a test-injection parameter (never set in production).
    Returns the resolved Path on success, ``None`` on any failure. Never raises.
    """
    if not _is_wsl_context():
        return None
    try:
        if not candidate.is_absolute():
            return None
        resolved = candidate.resolve(strict=False)
        root = Path(mnt_root) if mnt_root is not None else Path("/mnt")
        mnt_root_resolved = root.resolve(strict=False)
        if not resolved.is_relative_to(mnt_root_resolved):
            return None
        if not resolved.exists():
            return None
        if not resolved.is_dir() or candidate.is_symlink():
            return None
        return resolved
    except (OSError, ValueError):
        return None


def _looks_like_mnt_path(raw: str) -> bool:
    """True when ``raw`` is an absolute WSL /mnt/ path."""
    try:
        return Path(raw).is_absolute() and raw.replace("\\", "/").startswith("/mnt/")
    except (OSError, ValueError):
        return raw.startswith("/mnt/")


def _non_symlinked_fallback(env_var: str, fallback: Path) -> Path:
    """Return *fallback* unless it exists as a symlink.

    ``_is_safe_home_dir`` rejects symlinked env-var values, but the no-env-var
    fallback would otherwise be returned unchecked and every downstream
    read/write would land in whatever tree the link points at. Degrade to a
    Token-Optimizer-owned dir under home instead of following the link.
    """
    slug = (
        env_var.lower()
        .removeprefix("token_optimizer_")
        .removesuffix("_home").removesuffix("_dir")
        .replace("_", "-")
    ) or "runtime-home"
    try:
        if fallback.is_symlink():
            alt = _safe_home() / ".token-optimizer" / slug
            # Resolve outside the f-string so a diagnostic OSError does not
            # discard `alt` and fall through to returning the symlink itself.
            try:
                resolved = fallback.resolve(strict=False)
            except OSError:
                resolved = "<unresolvable>"
            _warn_once(
                f"[Token Optimizer] Warning: default runtime home {fallback} is a symlink "
                f"(resolves to {resolved}); refusing to follow it "
                f"into a foreign tree. Using {alt} instead."
            )
            return alt
    except OSError:
        # The symlink check itself raised: fail closed.
        return _safe_home() / ".token-optimizer" / slug
    return fallback


def _safe_home_from_env(env_var: str, fallback: Path, *, mnt_root: Path | None = None) -> Path:
    """Resolve a home-directory env var without letting it escape user home.

    Under WSL only, a value that fails the strict under-``$HOME`` guard is still
    accepted when it points at an absolute, existing, non-symlink directory
    under ``/mnt/`` (see ``_wsl_mnt_safe_home``). ``mnt_root`` is a
    test-injection parameter (never set in production).
    """
    raw_val = os.environ.get(env_var, "").strip()
    if not raw_val:
        return _non_symlinked_fallback(env_var, fallback)
    candidate = Path(raw_val).expanduser()
    if _is_safe_home_dir(candidate):
        return candidate.resolve(strict=False)
    mnt_result = _wsl_mnt_safe_home(candidate, mnt_root=mnt_root)
    if mnt_result is not None:
        return mnt_result
    hint = ""
    if _looks_like_mnt_path(raw_val):
        hint = " (a /mnt path is WSL-only; on native Windows use a real path)"
    _warn_once(
        f"[Token Optimizer] Warning: {env_var}={raw_val!r} rejected (not a safe directory). Using default.{hint}"
    )
    return _non_symlinked_fallback(env_var, fallback)


@functools.lru_cache(maxsize=None)
def detect_runtime() -> str:
    """Return the active runtime name: always ``"claude"`` (Claude Code only).

    ``TOKEN_OPTIMIZER_RUNTIME=claude`` is accepted; any other value is reported
    once on stderr and ignored.
    """
    override = os.environ.get(_RUNTIME_OVERRIDE, "").strip().lower()
    if override and override not in _VALID_RUNTIMES:
        _warn_bad_override(override)
    return _RUNTIME_CLAUDE


def _resolve_remote_host() -> str:
    """Body of :func:`remote_host` (see the order documented at
    ``_CLOUD_SESSION_ID_ENV``). Deliberately NOT cached: it is a handful of
    environment reads, and a cached answer outlives the environment it was
    computed from (a process, or a test, that changes the host env would keep
    the stale host). Never raises."""
    try:
        pinned = os.environ.get(_REMOTE_HOST_OVERRIDE_ENV, "").strip().lower()
        if pinned in (REMOTE_HOST_CLOUD, REMOTE_HOST_COWORK):
            return pinned
        if pinned in ("local", "none", "off"):
            return ""
        env_type = os.environ.get(_REMOTE_ENV_TYPE_ENV, "").strip().lower()
        if env_type.startswith("cloud"):
            return REMOTE_HOST_CLOUD
        if "cowork" in env_type:
            return REMOTE_HOST_COWORK
        if os.environ.get(_CLOUD_KIT_ENV, "").strip():
            return REMOTE_HOST_CLOUD
        if os.environ.get(_CLOUD_SESSION_ID_ENV, "").strip():
            return REMOTE_HOST_CLOUD
        for env_var in _CLAUDE_PLUGIN_ENVS:
            val = os.environ.get(env_var, "")
            if val and _COWORK_SYNCED_PLUGIN_MARKER in val.replace("\\", "/"):
                return REMOTE_HOST_COWORK
        # Observed in every Cowork VM. The cloud VM sets it too, but a cloud
        # VM always carries the session id and the cloud environment type,
        # which returned above, so reaching here with it means Cowork.
        if os.environ.get(_COWORK_CONTAINER_ENV, "").strip():
            return REMOTE_HOST_COWORK
        if _truthy_env(_COWORK_REMOTE_ENV):
            return REMOTE_HOST_UNKNOWN
    except Exception:
        pass
    return ""


def remote_host() -> str:
    """Which hosted VM this Claude Code process runs in: ``"cloud"``,
    ``"cowork"``, ``"remote"`` (a hosted VM of unknown kind) or ``""`` for a
    local machine.

    A REFINEMENT of the claude runtime, not a new runtime. Signals, in order:

      1. ``TOKEN_OPTIMIZER_REMOTE_HOST`` = ``cloud`` / ``cowork`` / ``local``:
         an explicit pin for anyone whose host exports an unexpected mix.
      2. ``CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE``: ``cloud_default`` (observed
         in the Anthropic-hosted VM) or any ``cloud*`` value means cloud; a
         value containing ``cowork`` means Cowork; anything else is no signal.
      3. ``TOKEN_OPTIMIZER_CLOUD_KIT_VERSION`` set (the cloud kit's runner
         exports it, only inside a VM with ``CLAUDE_CODE_REMOTE=true``): cloud.
      4. ``CLAUDE_CODE_REMOTE_SESSION_ID`` set (``cse_...``): cloud. Observed
         in every live cloud probe.
      5. ``CLAUDE_PLUGIN_ROOT`` / ``CLAUDE_PLUGIN_DATA`` under
         ``/plugins/synced/``, or ``CLAUDE_CODE_CONTAINER_ID`` set: Cowork.
         Only reached with no cloud evidence: the cloud VM carries both (a
         ``plugins/synced/`` dir for account plugin sync, and a container id),
         but always alongside the session id and environment type.
      6. ``CLAUDE_CODE_REMOTE`` truthy with none of the above: ``"remote"``.
         It is the documented "running in a remote web environment" signal
         (code.claude.com hooks docs) but says nothing about which host, so it
         earns neither the Cowork caveats nor the cloud lean profile.

    ``AI_AGENT`` is NOT a signal: native Claude Code (the local CLI)
    exports ``AI_AGENT=claude-code_<version>_harness`` into every hook
    subprocess, so the ``_harness`` marker is ambiguous (see PR #142).

    Never raises; a missing/blank env just contributes no signal.
    """
    return _resolve_remote_host()


def is_claude_code_cloud() -> bool:
    """True inside a Claude Code cloud session (claude.ai/code, ``--cloud``,
    routines) on positive evidence: the pin, the environment type, the kit's
    runner or the cloud session id. An ephemeral Ubuntu VM, running as root, no
    status line, no browser, thrown away when the session is reclaimed. A bare
    ``CLAUDE_CODE_REMOTE=true`` is not enough (see :func:`remote_host`).
    """
    return _resolve_remote_host() == REMOTE_HOST_CLOUD


def is_cowork() -> bool:
    """True when running inside Claude Cowork (a Claude Code VM host).

    A REFINEMENT of the claude runtime, not a new runtime: ``detect_runtime()``
    still returns ``"claude"`` inside Cowork. Resolved by :func:`remote_host`:
    the pin, a ``*cowork*`` environment type, or (with no cloud evidence) a
    ``/plugins/synced/`` plugin root/data path or ``CLAUDE_CODE_CONTAINER_ID``.
    ``CLAUDE_CODE_REMOTE`` alone does not mean Cowork. Never raises.
    """
    return _resolve_remote_host() == REMOTE_HOST_COWORK


def is_remote_vm() -> bool:
    """True in either hosted VM (Claude Code cloud or Cowork)."""
    return bool(remote_host())


def run_origin() -> str:
    """Where this process runs, for trends rows: ``cloud``, ``cowork``,
    ``remote`` (hosted VM of unknown kind) or ``local``. Lets a later import of a cloud VM's trends.db (or a teleported
    transcript) be told apart from the local machine's own rows."""
    return remote_host() or "local"


# --- Project config layer ---------------------------------------------------
# config.json lives in the user's home, which a Claude Code cloud VM throws away
# with the session, so opt-outs, consent and feature toggles reset every cloud
# session. A repo can carry them instead, in a committed, non-secret file:
#
#     $CLAUDE_PROJECT_DIR/.claude/token-optimizer.json
#
# CLOUD ONLY. The file is read only inside a Claude Code cloud VM
# (is_claude_code_cloud(): positive evidence, see remote_host()). On a desktop
# it is ignored entirely: there the user's own config.json persists, and a
# cloned repo must never steer machine-wide state (daemon_disabled stopping the
# global dashboard revive, pricing_tier rewriting the cost_saved_usd stored in
# the shared trends.db, v5 feature flags) just because a session opened in it.
#
# Precedence, highest first (every reader follows it):
#   1. environment variable (TOKEN_OPTIMIZER_*)
#   2. user config.json (~/.claude/token-optimizer/config.json, or the
#      plugin-data config the dashboard toggles write)
#   3. this project file
#   4. built-in default
# So a user's own choice always beats the repo's, and the repo only fills keys
# the user never set. Only the allowlisted, non-secret keys below are honoured
# (everything else is ignored), values must be booleans or short strings, the
# file must be a regular, non-symlink file under 64 KB, and Token Optimizer
# never writes it: a team commits it by hand.
PROJECT_CONFIG_RELPATH = (".claude", "token-optimizer.json")
_PROJECT_CONFIG_MAX_BYTES = 64 * 1024
_PROJECT_CONFIG_KEYS = frozenset({
    "read_cache_enabled",
    "daemon_disabled",
    "quality_bar_disabled",
    "vscode_ext_disabled",
    "pricing_tier",
})
# Feature gates (v5_quality_nudges, v5_bash_compress, ...). The onboarding
# marker v5_welcome_shown is excluded: consent and onboarding are a person's
# own record, never a repo's (and run.py's consent gate fails open on a fresh
# VM, so a cloud session is not blocked without it).
_PROJECT_CONFIG_KEY_RE = re.compile(r"^v5_(?!welcome_shown$)[a-z0-9_]{1,48}$")
_PROJECT_CONFIG_MAX_STR = 32


def _project_config_path():
    raw = os.environ.get("CLAUDE_PROJECT_DIR", "").strip()
    if not raw:
        return None
    try:
        root = Path(raw)
        if not root.is_absolute():
            return None
        return root.joinpath(*PROJECT_CONFIG_RELPATH)
    except (OSError, ValueError):
        return None


def project_config() -> dict:
    """The repo-scoped settings layer (see the block comment above), filtered
    to the allowlist. Empty outside a Claude Code cloud VM, and when
    CLAUDE_PROJECT_DIR is unset, the file is missing/unsafe/malformed, or
    nothing in it is allowed. Never raises."""
    if not is_claude_code_cloud():
        return {}
    return _project_config_file()


@functools.lru_cache(maxsize=None)
def _project_config_file() -> dict:
    path = _project_config_path()
    if path is None:
        return {}
    try:
        if path.is_symlink() or not path.is_file():
            return {}
        if path.stat().st_size > _PROJECT_CONFIG_MAX_BYTES:
            return {}
        data = json.loads(path.read_text(encoding="utf-8-sig"))
    except (OSError, ValueError, UnicodeDecodeError):
        return {}
    if not isinstance(data, dict):
        return {}
    out = {}
    for key, value in data.items():
        if not isinstance(key, str):
            continue
        if key not in _PROJECT_CONFIG_KEYS and not _PROJECT_CONFIG_KEY_RE.match(key):
            continue
        if isinstance(value, bool):
            out[key] = value
        elif isinstance(value, str) and 0 < len(value) <= _PROJECT_CONFIG_MAX_STR:
            out[key] = value
    return out


def project_config_value(key: str, default=None):
    """One key from :func:`project_config`, or ``default``."""
    return project_config().get(key, default)


def claude_home() -> Path:
    """Return Claude Code's home directory.

    Honors CLAUDE_CONFIG_DIR — Claude Code's official override for where it
    stores projects/, settings.json, etc. Claude Code permits CLAUDE_CONFIG_DIR
    to point ANYWHERE: containers, CI runners, a relocated config volume, a
    non-home ``$HOME``. Confining it to ``$HOME`` would silently re-pin those
    users to a stale ~/.claude. So this resolver accepts any ABSOLUTE,
    EXISTING, NON-SYMLINK directory (keeping the symlink + relative-path
    rejection for traversal safety) and only falls back to ~/.claude when the
    override is unset or unusable.

    statusline.js (_claudeHome) and vscode-extension/src/paths.ts
    (resolveClaudeDir) reimplement these rules; change all three together or
    the status line and the hooks read different dirs (#198).
    """
    fallback = _safe_home() / ".claude"
    raw = os.environ.get(_CLAUDE_CONFIG_DIR_ENV, "").strip()
    if not raw:
        return fallback
    try:
        # expanduser() raises RuntimeError for an unknown ~user (a typo, or ~\x
        # on POSIX). Uncaught, that crashed every hook at import; reject instead.
        candidate = Path(raw).expanduser()
        if candidate.is_absolute() and candidate.is_dir() and not candidate.is_symlink():
            return candidate.resolve(strict=False)
    except (OSError, RuntimeError):
        pass
    print(
        f"[Token Optimizer] Warning: {_CLAUDE_CONFIG_DIR_ENV}={raw!r} rejected "
        "(not an absolute, existing, non-symlink directory). Using default.",
        file=sys.stderr,
    )
    return fallback


def settings_env_value(name: str) -> str:
    """Read ``name`` from the ``env`` block of the user's settings.json.

    The single resolver for ``TOKEN_OPTIMIZER_*`` env knobs that out-of-process
    callers (hooks, tests, the daemon) need even when the host did not inject
    them. Scope is deliberately narrow: only the GLOBAL settings file
    (``claude_home() / "settings.json"``) is read — hooks run with the repo as
    cwd, so consulting project-level settings would let a checked-in
    ``.claude/settings.json`` silently repoint a security feature's config.

    Only a regular file is read: ``is_file()`` is False for a FIFO, socket,
    directory or broken symlink, so a special file at that path can never
    block ``open()`` on a hot hook path. Never raises; returns "" when unset.
    """
    try:
        path = claude_home() / "settings.json"
        if not path.is_file() or path.stat().st_size > 1_048_576:
            return ""
        with open(path, "r", encoding="utf-8") as f:
            settings = json.load(f)
        env_block = settings.get("env", {}) if isinstance(settings, dict) else {}
        if not isinstance(env_block, dict):
            return ""
        return str(env_block.get(name, "") or "").strip()
    except Exception:
        return ""


def runtime_home() -> Path:
    """Return the home directory used by the active runtime (Claude Code)."""
    return claude_home()


def runtime_home_for(runtime: str) -> Path:
    """Return the home directory a named runtime uses. Only Claude Code is
    supported, so this is always :func:`claude_home`."""
    return claude_home()


def plugin_data_env_vars() -> tuple[str, ...]:
    """Return plugin-data env vars in priority order."""
    return ("CLAUDE_PLUGIN_DATA", "TOKEN_OPTIMIZER_PLUGIN_DATA")


def runtime_name_for_humans() -> str:
    """Return a display label for logs and user-facing output."""
    # Cowork and Claude Code cloud are the claude runtime in a VM; label the
    # refinement without changing the runtime it resolves to.
    host = remote_host()
    if host == REMOTE_HOST_COWORK:
        return "Claude Code (Cowork)"
    if host == REMOTE_HOST_CLOUD:
        return "Claude Code (cloud)"
    return "Claude Code"
