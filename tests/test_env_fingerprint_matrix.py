"""Environment fingerprint matrix: one fixture per real runtime, end to end.

WHY THIS EXISTS
---------------
Runtime detection kept escaping to users while the suite was green (#176 #120
#198 #249 #209 #140 #141 #57, and on 2026-10-19 Claude Code cloud read as
Cowork). The detection tests that existed were unit tests: they monkeypatched
os.environ inside the pytest process, cleared lru caches by hand, often stubbed
the neighbouring signals, and asserted a return value. Three things they never
saw:

  * the WHOLE environment a host really hands a hook (a real CLI hook carries
    AI_AGENT=claude-code_<v>_harness, which is what broke #176; a real cloud VM
    carries CLAUDE_CODE_CONTAINER_ID, which is what made cloud read as Cowork),
  * a fresh process (no cache, nothing inherited from the developer's own
    Claude Code session: a suite run INSIDE Claude Code leaks CLAUDECODE=1 and
    CLAUDE_CODE_AUTO_COMPACT_WINDOW into every in-process test),
  * the user-visible outcome: which runtime home the state lands in, which
    denominator the context % uses, and whether a directory outside it was
    touched.

Every fixture below is a complete host environment built from scratch (never
os.environ), and the real hook command strings from hooks/hooks.json run it
through the shell, the launcher and run.py, against a copy of the plugin placed
where that host puts it. Assertions are about outcomes, with hand-worked
expected values.

EVIDENCE FOR EACH MARKER
------------------------
Markers come from live captures, issue reports or code comments that cite an
observation. Anything not observed is listed in the fixture's ``assumed``
field and repeated in REPORT-tests-env.md.

  CLI hook       #176 live capture (AI_AGENT=claude-code_<v>_harness on a native
                 hook); #120 env dump (CLAUDECODE, CLAUDE_CODE_ENTRYPOINT=cli,
                 CLAUDE_CODE_SESSION_ID); plugin root/data paths from
                 plugin_env.py's own layout.
  CLI Bash tool  #120 env dump + this session's own env on 2026-10-19 (Claude
                 Code 2.1.303): CLAUDECODE=1, CLAUDE_CODE_ENTRYPOINT=cli,
                 CLAUDE_CODE_CHILD_SESSION=1, AI_AGENT=claude-code_2-1-303_agent,
                 no CLAUDE_PLUGIN_ROOT / CLAUDE_PLUGIN_DATA.
  Cloud VM       FINDINGS.md P8/P9 (cse_01Au8fmq..., cse_01DWjCoV...): REMOTE,
                 REMOTE_SESSION_ID, CONTAINER_ID, ENVIRONMENT_TYPE=cloud_default,
                 ENTRYPOINT=remote_trigger, HOME=/root, repo at /home/user/<repo>,
                 a plugins/synced/<org>_<account>/ dir; P10 live pass: the cloud
                 kit's run.sh exports CLAUDE_PLUGIN_ROOT=<kit cache>,
                 PYTHONPYCACHEPREFIX and TOKEN_OPTIMIZER_CLOUD_KIT_VERSION.
  Cowork VM      COWORK_BUILD_PLAN.md 2026-08-13 live probe: CLAUDE_PLUGIN_ROOT=
                 /root/.claude/plugins/synced/..., AI_AGENT=..._harness,
                 CLAUDE_CODE_CONTAINER_ID present, root, cwd /home/claude;
                 SessionStart never fires there. ASSUMED: whether Cowork also
                 sets CLAUDE_CODE_REMOTE / REMOTE_SESSION_ID /
                 REMOTE_ENVIRONMENT_TYPE (no Cowork probe since cloud split).
  CLAUDE_CONFIG_DIR  #198: a config dir outside HOME.
  autoCompactWindow  #249 (settings.json "autoCompactWindow": 600000 on a 1M
                 model) and #209 (CLAUDE_CODE_AUTO_COMPACT_WINDOW env).

Run: python3 -m pytest tests/test_env_fingerprint_matrix.py -q
"""

from __future__ import annotations

import json
import os
import re
import shutil
import sqlite3
import stat
import subprocess
import sys
from dataclasses import dataclass, field, replace
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent
HOOKS_JSON = REPO / "hooks" / "hooks.json"
PY_DIR = str(Path(sys.executable).resolve().parent)

pytestmark = pytest.mark.skipif(
    os.name == "nt", reason="POSIX hook wire (bash launcher); the Windows wire is "
    "covered by the platform suite")

SID = "5e55a7e1-0000-4000-8000-00000000c0de"
MODEL = "claude-opus-5-5"          # 1M-native model (model window 1,000,000)
CONTEXT_TOKENS = 450_000           # input + cache_read + cache_creation in the last turn
SCHEDULERS = ("launchctl", "systemctl", "schtasks", "crontab", "loginctl")
PLUGIN_DATA_NAME = "token-optimizer-alexgreensh-token-optimizer"


# --------------------------------------------------------------------------- #
# Sandbox: one throwaway machine per test
# --------------------------------------------------------------------------- #

class Machine:
    """A fake machine rooted at ``root``: a home, a scheduler shim dir that
    records every call, a project, and a copy of the plugin wherever the host
    under test installs it."""

    def __init__(self, root: Path):
        self.root = root
        self.shims = root / "shims"
        self.calls = root / "scheduler-calls.log"
        self.tmp = root / "tmp"
        for d in (self.shims, self.tmp):
            d.mkdir(parents=True, exist_ok=True)
        for name in SCHEDULERS:
            shim = self.shims / name
            shim.write_text(f'#!/bin/sh\necho "{name} $*" >> "{self.calls}"\nexit 0\n')
            shim.chmod(shim.stat().st_mode | stat.S_IXUSR)

    def path(self, rel: str) -> Path:
        return self.root / rel.lstrip("/")

    def install_plugin(self, rel: str) -> Path:
        """Copy the Claude Code plugin (hooks + scripts, no dashboard assets)
        to ``rel``."""
        dst = self.path(rel)
        dst.mkdir(parents=True, exist_ok=True)
        ignore = shutil.ignore_patterns("__pycache__", "*.pyc", "assets")
        shutil.copytree(REPO / "hooks", dst / "hooks", ignore=ignore)
        shutil.copytree(REPO / "skills" / "token-optimizer", dst / "skills" / "token-optimizer", ignore=ignore)
        if (REPO / ".claude-plugin").is_dir():
            shutil.copytree(REPO / ".claude-plugin", dst / ".claude-plugin", ignore=ignore)
        # A real install has run before: compile now so the first hook does not
        # spend the PostToolUse runner's 2.5s self-budget compiling measure.py
        # (on a slow CI runner it then rightly skips and prints nothing, which
        # read as a missing envelope). Hosts that move bytecode elsewhere
        # (hosted VMs) still compile on first use, as they do in real life.
        import compileall
        compileall.compile_dir(str(dst), quiet=1)
        return dst

    def base_env(self, home: Path) -> dict:
        return {
            "HOME": str(home),
            "PATH": f"{self.shims}:{PY_DIR}:/usr/bin:/bin:/usr/sbin:/sbin",
            "LANG": "en_US.UTF-8",
            "TMPDIR": str(self.tmp),
        }

    def files(self) -> set[str]:
        out = set()
        for p in self.root.rglob("*"):
            rel = p.relative_to(self.root).as_posix()
            if p.is_file() and "/.cache/token-optimizer/pycache/" not in "/" + rel \
                    and "/Library/Caches/" not in "/" + rel and not rel.startswith(("tmp/", "shims/")) \
                    and rel != "scheduler-calls.log":
                out.add(rel)
        return out

    def scheduler_calls(self) -> list[str]:
        try:
            return self.calls.read_text().splitlines()
        except OSError:
            return []


def write_transcript(path: Path, cwd: Path, *, model: str = MODEL, tokens: int = CONTEXT_TOKENS,
                     prompt: str = "fix the failing login test") -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    rows = [
        {"type": "user", "sessionId": SID, "cwd": str(cwd), "timestamp": "2026-10-19T10:00:00Z",
         "message": {"role": "user", "content": prompt}},
        {"type": "assistant", "sessionId": SID, "cwd": str(cwd), "timestamp": "2026-10-19T10:00:05Z",
         "message": {"role": "assistant", "model": model, "content": [{"type": "text", "text": "ok"}],
                     "usage": {"input_tokens": 0, "cache_read_input_tokens": tokens,
                               "cache_creation_input_tokens": 0, "output_tokens": 100}}},
    ]
    path.write_text("".join(json.dumps(r, ensure_ascii=False) + "\n" for r in rows), encoding="utf-8")


def claude_hook_commands(event: str, tool: str | None = None, hooks_json: Path = HOOKS_JSON) -> list[str]:
    """The real command strings hooks.json registers for ``event`` (and, for
    tool events, the groups whose matcher covers ``tool``)."""
    groups = json.loads(hooks_json.read_text(encoding="utf-8"))["hooks"].get(event, [])
    out = []
    for g in groups:
        matcher = g.get("matcher")
        if tool is not None and matcher and not re.fullmatch(matcher, tool):
            continue
        for h in g.get("hooks", []):
            if h.get("type") == "command":
                out.append(h["command"])
    return out


def run_shell(command: str, env: dict, cwd: Path, payload: dict | None = None,
              timeout: int = 90) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["/bin/sh", "-c", command], input=json.dumps(payload or {}, ensure_ascii=False),
        capture_output=True, text=True, encoding="utf-8", errors="replace",
        env=env, cwd=str(cwd), timeout=timeout)


def probe(env: dict, cwd: Path, scripts: Path) -> dict:
    """What a fresh TO process concludes about its host. Runs in a brand-new
    interpreter with exactly ``env``: no cache, nothing inherited."""
    code = (
        "import json, sys; sys.path.insert(0, sys.argv[1]);"
        "import runtime_env as r, plugin_env as p;"
        "d = p.resolve_plugin_data_dir();"
        "print(json.dumps({'runtime': r.detect_runtime(), 'host': r.remote_host(),"
        " 'label': r.runtime_name_for_humans(), 'home': str(r.runtime_home()),"
        " 'origin': r.run_origin(), 'plugin_data': str(d) if d else ''}))"
    )
    proc = subprocess.run([sys.executable, "-I", "-c", code, str(scripts)], capture_output=True,
                          text=True, env=env, cwd=str(cwd), timeout=60)
    assert proc.returncode == 0, proc.stderr
    return json.loads(proc.stdout.strip().splitlines()[-1])


# --------------------------------------------------------------------------- #
# The fingerprints
# --------------------------------------------------------------------------- #

@dataclass
class Host:
    """A runtime as a hook sees it. Paths are machine-relative."""
    name: str
    evidence: str
    home: str                      # $HOME
    plugin: str                    # where the host installs the plugin
    project: str                   # the session cwd
    env: dict                      # host env on top of Machine.base_env (values may use {plugin} {home} {root})
    runtime: str                   # expected detect_runtime()
    host: str                      # expected remote_host()
    label: str                     # expected runtime_name_for_humans()
    state_root: str                # where TO state must land (machine-relative)
    transcript_root: str = ""      # <claude home>/projects, for Claude hosts
    events: tuple = ("SessionStart", "UserPromptSubmit", "PostToolUse")
    other_homes: tuple = ()        # dirs (machine-relative, may use {home}) that must stay untouched
    assumed: tuple = ()
    settings: dict = field(default_factory=dict)  # written to <claude home>/settings.json
    marketplace_install: bool = False  # registered in <claude home>/plugins/installed_plugins.json


CLI_PLUGIN = "home/alex/.claude/plugins/cache/alexgreensh-token-optimizer/token-optimizer/5.13.51"

HOSTS = {
    # Native Claude Code CLI on a desktop.
    "cli": Host(
        name="cli",
        evidence="#176 live AI_AGENT capture; #120 env dump",
        home="home/alex", plugin=CLI_PLUGIN, project="home/alex/work/app",
        env={"CLAUDECODE": "1", "CLAUDE_CODE_ENTRYPOINT": "cli", "CLAUDE_CODE_SESSION_ID": SID,
             "AI_AGENT": "claude-code_2.1.258_harness",
             "CLAUDE_PLUGIN_ROOT": "{plugin}",
             "CLAUDE_PLUGIN_DATA": "{home}/.claude/plugins/data/" + PLUGIN_DATA_NAME},
        runtime="claude", host="", label="Claude Code",
        state_root="home/alex/.claude", transcript_root="home/alex/.claude/projects",
        marketplace_install=True),
    # #198: Claude Code relocated with CLAUDE_CONFIG_DIR, outside HOME.
    "cli_config_dir": Host(
        name="cli_config_dir",
        evidence="#198 (statusline + hooks split state when CLAUDE_CONFIG_DIR was ignored)",
        home="home/alex", plugin="srv/claude-config/plugins/cache/alexgreensh-token-optimizer/token-optimizer/5.13.51",
        project="home/alex/work/app",
        env={"CLAUDECODE": "1", "CLAUDE_CODE_ENTRYPOINT": "cli", "CLAUDE_CODE_SESSION_ID": SID,
             "AI_AGENT": "claude-code_2.1.258_harness",
             "CLAUDE_CONFIG_DIR": "{root}/srv/claude-config",
             "CLAUDE_PLUGIN_ROOT": "{plugin}",
             "CLAUDE_PLUGIN_DATA": "{root}/srv/claude-config/plugins/data/" + PLUGIN_DATA_NAME},
        runtime="claude", host="", label="Claude Code",
        state_root="srv/claude-config", transcript_root="srv/claude-config/projects",
        other_homes=("{home}/.claude",), marketplace_install=True),
    # #93-style unusual home plus a non-English user name (#127 #73 users):
    # spaces and non-ASCII in every path the hooks touch, Hebrew locale.
    "cli_unicode_home": Host(
        name="cli_unicode_home",
        evidence="#93 (non-standard HOME), #73/#127 (he_IL users); assumed: path shape",
        home="Users/José Núñez אלכס",
        plugin="Users/José Núñez אלכס/.claude/plugins/cache/alexgreensh-token-optimizer/token-optimizer/5.13.51",
        project="Users/José Núñez אלכס/עבודה/my app",
        env={"CLAUDECODE": "1", "CLAUDE_CODE_ENTRYPOINT": "cli", "CLAUDE_CODE_SESSION_ID": SID,
             "AI_AGENT": "claude-code_2.1.258_harness", "LANG": "he_IL.UTF-8", "LC_ALL": "he_IL.UTF-8",
             "CLAUDE_PLUGIN_ROOT": "{plugin}",
             "CLAUDE_PLUGIN_DATA": "{home}/.claude/plugins/data/" + PLUGIN_DATA_NAME},
        runtime="claude", host="", label="Claude Code",
        state_root="Users/José Núñez אלכס/.claude", transcript_root="Users/José Núñez אלכס/.claude/projects",
        marketplace_install=True, assumed=("user name / project path shape",)),
    # Claude Code cloud VM with the cloud kit (P10 live pass).
    "cloud": Host(
        name="cloud",
        evidence="FINDINGS.md P8/P9 env, P10 kit run.sh exports",
        home="root", plugin="root/.cache/token-optimizer-cloud/5.13.51", project="home/user/app",
        env={"CLAUDE_CODE_REMOTE": "true",
             "CLAUDE_CODE_REMOTE_SESSION_ID": "cse_01Au8fmq3iUyLMULzXTMuy5o",
             "CLAUDE_CODE_CONTAINER_ID": "container_01ABCDEF",
             "CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE": "cloud_default",
             "CLAUDE_CODE_ENTRYPOINT": "remote_trigger",
             "CLAUDE_PLUGIN_ROOT": "{plugin}",
             "PYTHONPYCACHEPREFIX": "{home}/.cache/token-optimizer-cloud/pycache",
             "TOKEN_OPTIMIZER_CLOUD_KIT_VERSION": "5.13.51"},
        runtime="claude", host="cloud", label="Claude Code (cloud)",
        state_root="root/.claude", transcript_root="root/.claude/projects",
        other_homes=("{home}/.claude/plugins/synced",),
        assumed=("container id value shape",)),
    # Cowork VM (2026-08-13 live probe). No SessionStart there.
    "cowork": Host(
        name="cowork",
        evidence="COWORK_BUILD_PLAN.md 2026-08-13 live probe",
        home="root", plugin="root/.claude/plugins/synced/org-uuid_account-uuid/token-optimizer",
        project="home/claude",
        env={"CLAUDE_CODE_CONTAINER_ID": "container_01COWORK",
             "AI_AGENT": "claude-code_2-1-231_harness",
             "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "80",
             "CLAUDE_PLUGIN_ROOT": "{plugin}"},
        runtime="claude", host="cowork", label="Claude Code (Cowork)",
        state_root="root/.claude", transcript_root="root/.claude/projects",
        events=("UserPromptSubmit", "PostToolUse"),
        assumed=("CLAUDE_CODE_REMOTE / REMOTE_SESSION_ID / REMOTE_ENVIRONMENT_TYPE unset in Cowork "
                 "(not captured by the 2026-08-13 probe)",)),
}


def materialize(m: Machine, h: Host) -> tuple[dict, Path, Path, Path]:
    """Build the machine for host ``h``. Returns (env, home, project, plugin)."""
    home = m.path(h.home)
    project = m.path(h.project)
    home.mkdir(parents=True, exist_ok=True)
    project.mkdir(parents=True, exist_ok=True)
    plugin = m.install_plugin(h.plugin)
    subs = {"plugin": str(plugin), "home": str(home), "root": str(m.root)}
    env = m.base_env(home)
    for k, v in h.env.items():
        env[k] = v.format(**subs)
    if h.transcript_root:
        claude_home = m.path(h.transcript_root).parent
        claude_home.mkdir(parents=True, exist_ok=True)
        settings = {"model": MODEL, **h.settings}
        (claude_home / "settings.json").write_text(json.dumps(settings))
        if h.marketplace_install:
            # What Claude Code writes for a marketplace install: the registry
            # entry and the plugin's data dir (CLAUDE_PLUGIN_DATA).
            (claude_home / "plugins" / "data" / PLUGIN_DATA_NAME).mkdir(parents=True, exist_ok=True)
            (claude_home / "plugins" / "installed_plugins.json").write_text(json.dumps({
                "version": 2, "plugins": {"token-optimizer@alexgreensh-token-optimizer": [
                    {"scope": "user", "installPath": str(plugin), "version": "5.13.51"}]}}))
    return env, home, project, plugin


def transcript_for(m: Machine, h: Host, project: Path) -> Path:
    enc = re.sub(r"[^A-Za-z0-9]", "-", str(project))
    return m.path(h.transcript_root) / enc / f"{SID}.jsonl"


def run_session(m: Machine, h: Host, env: dict, project: Path, transcript: Path,
                prompt: str = "fix the failing login test") -> dict:
    """Drive the host's hook events the way Claude Code does. Returns the raw
    stdout per event so callers can check envelopes."""
    out = {}
    base = {"session_id": SID, "transcript_path": str(transcript), "cwd": str(project)}
    find_out = "\n".join(f"./src/pkg{i // 50}/module_{i}.py" for i in range(500))
    payloads = {
        "SessionStart": {**base, "hook_event_name": "SessionStart", "source": "startup"},
        "UserPromptSubmit": {**base, "hook_event_name": "UserPromptSubmit", "prompt": prompt},
        "PostToolUse": {**base, "hook_event_name": "PostToolUse", "tool_name": "Bash",
                        "tool_use_id": "toolu_01FINGERPRINT",
                        "tool_input": {"command": "find . -name '*.py'"},
                        "tool_response": {"stdout": find_out, "stderr": "", "interrupted": False}},
    }
    for event in h.events:
        tool = "Bash" if event == "PostToolUse" else None
        for cmd in claude_hook_commands(event, tool):
            proc = run_shell(cmd, env, project, payloads[event])
            assert proc.returncode == 0, f"{h.name} {event} exit {proc.returncode}: {proc.stderr[-800:]}"
            out.setdefault(event, []).append(proc.stdout)
    return out


@pytest.fixture
def machine(tmp_path):
    return Machine(tmp_path / "m")


# --------------------------------------------------------------------------- #
# 1. Detection, in a fresh process with the host's whole environment
# --------------------------------------------------------------------------- #

@pytest.mark.parametrize("name", list(HOSTS))
def test_fresh_process_detects_the_host(machine, name):
    h = HOSTS[name]
    env, home, project, plugin = materialize(machine, h)
    got = probe(env, project, plugin / "skills" / "token-optimizer" / "scripts")
    assert (got["runtime"], got["host"], got["label"]) == (h.runtime, h.host, h.label), got
    assert got["origin"] == (h.host or "local")
    # State home: the runtime home TO writes under is the host's own.
    assert Path(got["home"]) == machine.path(h.state_root).resolve(), got


# --------------------------------------------------------------------------- #
# 2. State lands in the host's own home and nowhere else
# --------------------------------------------------------------------------- #

@pytest.mark.parametrize("name", list(HOSTS))
def test_session_state_stays_in_the_hosts_own_home(machine, name):
    h = HOSTS[name]
    env, home, project, plugin = materialize(machine, h)
    transcript = transcript_for(machine, h, project)
    write_transcript(transcript, project)
    before = machine.files()
    run_session(machine, h, env, project, transcript)
    new = machine.files() - before
    # The runtime home, plus the per-user cache dir (python-launcher's
    # interpreter cache, bytecode): both are the user's own, outside any repo.
    allowed = (h.state_root.rstrip("/") + "/", h.home + "/.cache/")
    stray = sorted(f for f in new if not f.startswith(allowed))
    assert not stray, f"{name}: files written outside {h.state_root}: {stray[:10]}"
    # Positive control: the session really ran (a quality cache for THIS
    # session exists), so "nothing stray" is not vacuous.
    assert any("/quality-cache-" in f and f.endswith(f"{SID}.json") for f in new), sorted(new)[:20]
    # The plugin install and the user's repo get no state (a write into the
    # plugin dir is lost on the next update; one into the repo gets committed).
    # Bytecode beside the plugin's own scripts is Python's cache and intended
    # on a desktop (tests/test_cloud_parity.py pins where it goes in a VM).
    for d in (plugin, project):
        rel = d.relative_to(machine.root).as_posix() + "/"
        wrote = [f for f in new if f.startswith(rel) and "/__pycache__/" not in f]
        assert not wrote, f"{name}: wrote into {rel}: {wrote[:5]}"
    # A home the host does not use is untouched.
    subs = {"home": str(home)}
    for other in h.other_homes:
        rel = Path(other.format(**subs)).relative_to(machine.root).as_posix() + "/"
        touched = sorted(f for f in new if f.startswith(rel))
        assert not touched, f"{name}: wrote into another home {rel}: {touched[:5]}"


# --------------------------------------------------------------------------- #
# 3. Trends rows say where they were recorded; cloud is lean
# --------------------------------------------------------------------------- #

@pytest.mark.parametrize("name", list(HOSTS))
def test_compression_rows_carry_the_hosts_origin(machine, name):
    h = HOSTS[name]
    env, home, project, plugin = materialize(machine, h)
    transcript = transcript_for(machine, h, project)
    write_transcript(transcript, project)
    run_session(machine, h, env, project, transcript)
    dbs = list(machine.path(h.state_root).rglob("trends.db"))
    assert len(dbs) == 1, dbs
    con = sqlite3.connect(str(dbs[0]))
    try:
        origins = {r[0] for r in con.execute("SELECT origin FROM compression_events")}
    finally:
        con.close()
    # The 500-line find output was compressed (positive control) and every row
    # names this host, never another one.
    assert origins == {h.host or "local"}, origins


def test_cloud_vm_session_is_lean(machine):
    """FINDINGS.md: the cloud VM is thrown away, so desktop upkeep there is
    wasted work, and a settings.json rewrite lands in the VM's only config
    (lean profile, measure._remote_lean_profile). The user-visible contract:
    the session leaves settings.json byte-identical and never calls a service
    manager. Positive control: the same session with the documented opt-out
    TOKEN_OPTIMIZER_REMOTE_LEAN=0 does rewrite settings.json, so the check can
    see a write when one happens."""
    h = HOSTS["cloud"]
    results = {}
    for lean in ("default", "0"):
        m = Machine(machine.root.parent / f"lean-{lean}")
        env, home, project, plugin = materialize(m, h)
        if lean == "0":
            env["TOKEN_OPTIMIZER_REMOTE_LEAN"] = "0"
        settings = m.path(h.state_root) / "settings.json"
        before = settings.read_bytes()
        transcript = transcript_for(m, h, project)
        write_transcript(transcript, project)
        run_session(m, h, env, project, transcript)
        results[lean] = (settings.read_bytes() == before, m.scheduler_calls())
    assert results["default"] == (True, []), results
    assert results["0"][0] is False, "positive control: opt-out session did not touch settings.json"


# --------------------------------------------------------------------------- #
# 4. Context fill: which window is the denominator (#249 #209 #198)
# --------------------------------------------------------------------------- #

def _quality_cache(machine: Machine, h: Host) -> dict:
    caches = list(machine.path(h.state_root).rglob(f"quality-cache-{SID}.json"))
    assert len(caches) == 1, caches
    return json.loads(caches[0].read_text())["breakdown"]["context_fill_degradation"]


# 450,000 tokens of context on a 1,000,000-token model:
#   no override          -> 45% of the model window
#   600k compact window  -> 450/600 = 75% of the compact window, 45% of the model
FILL_CASES = {
    "default": ({}, {}, 45.0, False),
    "settings_autoCompactWindow": ({"autoCompactWindow": 600000}, {}, 75.0, True),        # #249
    "env_auto_compact_window": ({}, {"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "600000"}, 75.0, True),  # #209
}


@pytest.mark.parametrize("host_name", ["cli", "cli_config_dir"])
@pytest.mark.parametrize("case", list(FILL_CASES))
def test_context_fill_uses_the_users_compact_window(machine, host_name, case):
    settings, extra_env, want_fill, reduced = FILL_CASES[case]
    base = HOSTS[host_name]
    h = Host(**{**base.__dict__, "settings": settings, "events": ("SessionStart", "UserPromptSubmit")})
    env, home, project, plugin = materialize(machine, h)
    env.update(extra_env)
    if host_name == "cli_config_dir":
        # A decoy ~/.claude/settings.json with a DIFFERENT window: CLAUDE_CONFIG_DIR
        # users must get their real settings, not the stale home copy (#198).
        decoy = home / ".claude"
        decoy.mkdir(parents=True, exist_ok=True)
        (decoy / "settings.json").write_text(json.dumps({"autoCompactWindow": 300000}))
    transcript = transcript_for(machine, h, project)
    write_transcript(transcript, project)
    run_session(machine, h, env, project, transcript)
    fill = _quality_cache(machine, h)
    assert fill["model_context_window"] == 1_000_000
    assert abs(fill["fill_pct"] - want_fill) < 0.5, fill
    assert bool(fill.get("compact_window_reduced")) is reduced, fill
    assert abs(fill["model_fill_pct"] - 45.0) < 0.5, fill
    if reduced:
        assert fill["compact_window"] == 600000, fill
        # What the user reads (#249): the % is named as a share of the 600k
        # compact window, with the model-window share beside it.
        sys.path.insert(0, str(REPO / "skills" / "token-optimizer" / "scripts"))
        import measure  # noqa: E402  (pure label renderer; no state)
        note = measure._format_window_note(fill)
        assert "600k compact window" in note and "45% of 1M model window" in note, note


# --------------------------------------------------------------------------- #
# 5. The command shell preamble (#120): what the MODEL's Bash tool runs
# --------------------------------------------------------------------------- #

# The Bash-tool env of a live Claude Code 2.1.303 session (2026-10-19) and the
# #120 dump: no CLAUDE_PLUGIN_ROOT / CLAUDE_PLUGIN_DATA in a Bash tool call.
CC_BASH_TOOL_ENV = {"CLAUDECODE": "1", "CLAUDE_CODE_ENTRYPOINT": "cli", "CLAUDE_CODE_SESSION_ID": SID,
                    "CLAUDE_CODE_CHILD_SESSION": "1", "AI_AGENT": "claude-code_2-1-303_agent"}


def test_quick_command_end_to_end_in_a_claude_bash_tool(machine):
    """#120 as the user hit it: /token-optimizer:quick run by the model's Bash
    tool (no plugin env) must report Claude Code's window. Runs the command's
    own resolver block and run line against an installed plugin."""
    h = HOSTS["cli"]
    env, home, project, plugin = materialize(machine, h)
    for k in ("CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA", "AI_AGENT"):
        env.pop(k, None)
    env.update(CC_BASH_TOOL_ENV)
    transcript = transcript_for(machine, h, project)
    write_transcript(transcript, project)
    md = (REPO / "commands" / "quick.md").read_text(encoding="utf-8")
    end_marker = 'Is Token Optimizer installed?"; exit 1; fi'
    script = md[md.index('TO_ROOT="${CLAUDE_PLUGIN_ROOT}"'):md.index(end_marker) + len(end_marker)] + "\n"
    script += 'bash "$TO_LAUNCHER" "$MEASURE_PY" quick --json\n'
    proc = subprocess.run(["bash", "-c", script], env=env, cwd=str(project), capture_output=True,
                          text=True, timeout=120)
    assert proc.returncode == 0, proc.stderr[-1500:]
    out = json.loads(proc.stdout[proc.stdout.index("{"):])
    assert out["context_window"] == 1_000_000, out.get("context_source")


# --------------------------------------------------------------------------- #
# 6. #140: another plugin's CLAUDE_PLUGIN_DATA leaks into the Bash tool
# --------------------------------------------------------------------------- #

def test_archived_result_expands_when_a_foreign_plugin_data_leaked_in(machine):
    """#140 as the user hit it: the PostToolUse hook archived a big result and
    told the model to run `measure.py expand <id>`. The model's Bash tool had a
    foreign CLAUDE_PLUGIN_DATA (another plugin appended its own to
    CLAUDE_ENV_FILE), the CLI looked in that plugin's dir and answered
    "Tool result not found" while the re-fetch guard blocked a re-run."""
    h = HOSTS["cli"]
    env, home, project, plugin = materialize(machine, h)
    transcript = transcript_for(machine, h, project)
    write_transcript(transcript, project)
    run_session(machine, h, env, project, transcript)
    foreign = home / ".claude" / "plugins" / "data" / "other-plugin-othermarket"
    (foreign / "data").mkdir(parents=True)
    bash_env = {k: v for k, v in env.items() if k not in ("CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA", "AI_AGENT")}
    bash_env.update(CC_BASH_TOOL_ENV)
    bash_env["CLAUDE_PLUGIN_DATA"] = str(foreign)
    measure_py = plugin / "skills" / "token-optimizer" / "scripts" / "measure.py"
    proc = subprocess.run(["bash", str(plugin / "hooks" / "python-launcher.sh"), str(measure_py),
                           "expand", "toolu_01FINGERPRINT"], env=bash_env, cwd=str(project),
                          capture_output=True, text=True, timeout=120)
    assert proc.returncode == 0 and "not found" not in (proc.stdout + proc.stderr).lower(), \
        (proc.stdout[-500:], proc.stderr[-500:])
    # Hand-built input: 500 paths, the last one is module_499.py.
    assert "module_499.py" in proc.stdout and "module_0.py" in proc.stdout


# --------------------------------------------------------------------------- #
# 7. #73 (non-English locale) and #192 (Claude Desktop WSL 2 launcher):
#    `health` against a process table shaped like the reporters' machines
# --------------------------------------------------------------------------- #
# A fake `ps` stands in for the OS, nothing inside Token Optimizer is stubbed:
# the CLI really spawns `ps`, really parses its output. Like real ps, the fake
# prints lstart in the caller's locale (#73 quoted the he_IL.UTF-8 form) unless
# LC_ALL/LC_TIME is C. The table holds one terminal CLI session and the #192
# Claude Desktop WSL 2 tree (systemd -> server --serve -> ccd-cli/<version>),
# with PIDs above any real pid_max so /proc lookups find nothing.

FAKE_PS = r'''#!/bin/sh
H="$PSHOME"
case "$LC_ALL$LC_TIME" in
  *C*) L1="Mon Oct 19 09:00:00 2026"; L2="Mon Oct 19 09:30:00 2026" ;;
  *)   L1="אוק 19 2026 09:00:00";     L2="אוק 19 2026 09:30:00" ;;
esac
case "$*" in
  *lstart,etime,command*)
    echo "    PID   PPID   UID TTY      STARTED                      ELAPSED COMMAND"
    echo "9100100      1 $PSUID ttys001  $L1     01:00:00 /bin/zsh -l"
    echo "9100101 9100100 $PSUID ttys001  $L1     01:00:00 claude --model opus"
    echo "9100200      1 $PSUID ??       $L2        30:00 $H/.claude/remote/srv/abc123/server --serve --socket $H/.claude/remote/run/x/sock"
    echo "9100201 9100200 $PSUID ??       $L2        30:00 $H/.claude/remote/ccd-cli/2.1.271 --output-format stream-json --verbose --input-format stream-json --effort high --model opus"
    ;;
  *pid,ppid,comm*)
    echo "    PID   PPID COMM"
    echo "9100100      1 /bin/zsh"
    echo "9100101 9100100 claude"
    echo "9100200      1 $H/.claude/remote/srv/abc123/server"
    echo "9100201 9100200 $H/.claude/remote/ccd-cli/2.1.271"
    ;;
esac
exit 0
'''


@pytest.mark.parametrize("locale_name", ["en_US.UTF-8", "he_IL.UTF-8"])
def test_health_sees_terminal_and_desktop_wsl_sessions_in_any_locale(machine, locale_name):
    home = machine.path("home/alex")
    (home / ".claude").mkdir(parents=True)
    bindir = machine.root / "fakebin"
    bindir.mkdir()
    (bindir / "ps").write_text(FAKE_PS, encoding="utf-8")
    (bindir / "ps").chmod(0o755)
    env = machine.base_env(home)
    env.update({"PATH": f"{bindir}:{env['PATH']}", "PSHOME": str(home), "PSUID": str(os.getuid()),
                "LANG": locale_name, "LC_ALL": locale_name})
    measure_py = REPO / "skills" / "token-optimizer" / "scripts" / "measure.py"
    proc = subprocess.run(["bash", str(REPO / "hooks" / "python-launcher.sh"), str(measure_py), "health"],
                          env=env, cwd=str(home), capture_output=True, text=True, encoding="utf-8",
                          errors="replace", timeout=120)
    assert proc.returncode == 0, proc.stderr[-800:]
    out = proc.stdout
    assert "RUNNING SESSIONS (2)" in out, out
    assert "PID 9100101" in out, out          # the terminal CLI session
    assert "PID 9100201" in out, out          # the Claude Desktop WSL 2 session (#192)


# --------------------------------------------------------------------------- #
# 9. Checkpoint git label: independent of repo size and branch-name script
# --------------------------------------------------------------------------- #
# git's --short abbreviation grows with the object count, so a test that
# compared against `git rev-parse --short HEAD` of THIS repo passed in CI's
# shallow clone and failed in a full one (2026-10-19, fb2dadee). Here a tiny
# repo is told to abbreviate to 12 (core.abbrev), which is what a large repo
# does on its own, so the label rule is checked the same way everywhere.

def test_checkpoint_git_label_ignores_abbrev_length_and_keeps_unicode_branch(tmp_path):
    repo = tmp_path / "repo"
    repo.mkdir()
    git = ["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"]
    env = {"HOME": str(tmp_path), "PATH": "/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin",
           "GIT_CONFIG_NOSYSTEM": "1", "LANG": "en_US.UTF-8"}
    def run(*args):
        return subprocess.run([*git, *args], cwd=str(repo), env=env, capture_output=True, text=True,
                              check=True).stdout.strip()
    run("init", "-q", "-b", "פיצר/login")
    run("config", "core.abbrev", "12")
    (repo / "a.txt").write_text("x")
    run("add", "a.txt")
    run("commit", "-q", "-m", "init")
    head = run("rev-parse", "HEAD")
    assert len(run("rev-parse", "--short", "HEAD")) == 12   # the big-repo condition holds
    code = ("import json, sys; sys.path.insert(0, sys.argv[1]); import measure;"
            "print(json.dumps(measure._capture_git_state(cwd=sys.argv[2]), ensure_ascii=False))")
    proc = subprocess.run([sys.executable, "-I", "-c", code, str(REPO / "skills" / "token-optimizer" / "scripts"),
                           str(repo)], env=env,
                          capture_output=True, text=True, encoding="utf-8", timeout=120)
    assert proc.returncode == 0, proc.stderr[-500:]
    branch, sha = json.loads(proc.stdout.strip().splitlines()[-1])
    assert branch == "פיצר/login"
    assert sha == head[:7]


# --------------------------------------------------------------------------- #
# 10. What the host reads back: envelopes name the firing event (#176 #162
#     #177), and a worktree-isolated session's Bash commands are left alone (#141)
# --------------------------------------------------------------------------- #

def _envelopes(stdouts):
    for raw in stdouts:
        raw = raw.strip()
        if raw:
            yield json.loads(raw)   # one JSON document per hook, or nothing


@pytest.mark.parametrize("name", list(HOSTS))
def test_every_hook_envelope_names_the_event_that_fired_it(machine, name):
    """Claude Code rejects a hook whose hookEventName differs from the firing
    event ("expected 'UserPromptSubmit' but got 'SessionStart'"). #176 got
    there through a host misdetection, #162 through a static runtime check."""
    h = HOSTS[name]
    env, home, project, plugin = materialize(machine, h)
    env["TOKEN_OPTIMIZER_VERBOSITY_STEER"] = "1"  # the prompt nudge is verbosity-steer, default OFF (row 11)
    transcript = transcript_for(machine, h, project)
    # 800k of 1M: high enough that the prompt hook speaks, so its envelope is exercised.
    write_transcript(transcript, project, tokens=800_000)
    outs = run_session(machine, h, env, project, transcript)
    seen = set()
    for event, stdouts in outs.items():
        for doc in _envelopes(stdouts):
            hso = doc.get("hookSpecificOutput")
            if hso is not None:
                seen.add(event)
                assert hso.get("hookEventName") == event, (event, doc)
    # Positive control: both a tool hook and the prompt hook printed one.
    # Cowork's prompt hook answers this fill with a user-facing systemMessage
    # (no event name).
    want = {"PostToolUse"} if name == "cowork" else {"PostToolUse", "UserPromptSubmit"}
    assert want <= seen, f"{name}: envelopes seen only for {sorted(seen)}"


@pytest.mark.parametrize("name", ["cli", "cli_config_dir", "cli_unicode_home"])
def test_worktree_isolated_session_bash_commands_pass_through(machine, name):
    """#141: Claude Code's worktree isolation guard refuses any Bash command it
    cannot statically verify, so a rewritten command fails in a session whose
    cwd is under .claude/worktrees/. The PreToolUse Bash hook must answer
    nothing there (it is also never allowed to approve a command)."""
    h = HOSTS[name]
    env, home, project, plugin = materialize(machine, h)
    wt = project / ".claude" / "worktrees" / "feat-x"
    wt.mkdir(parents=True)
    (wt / ".git").write_text(f"gitdir: {project}/.git/worktrees/feat-x\n")
    payload = {"session_id": SID, "cwd": str(wt), "hook_event_name": "PreToolUse",
               "tool_name": "Bash", "tool_input": {"command": "ls src"}}
    assert claude_hook_commands("PreToolUse", "Bash") == []
    # Keep the shared module silent even when invoked directly by an old setup.
    proc = subprocess.run([sys.executable, str(SCRIPTS / "bash_hook.py"), "--quiet"],
                          env=env, cwd=wt, input=json.dumps(payload),
                          capture_output=True, text=True, timeout=10)
    assert proc.returncode == 0, proc.stderr[-500:]
    assert proc.stdout.strip() == "", proc.stdout


SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"


# --------------------------------------------------------------------------- #
# Repairing a statusLine that points at a statusline.js that is gone
# --------------------------------------------------------------------------- #

SL_JS = "skills/token-optimizer/scripts/statusline.js"
# A script (install.sh) install: not under /plugins/cache/, so the old
# cache-root heal never applied to it.
SCRIPT_INSTALL = replace(HOSTS["cli"], name="cli_script_install",
                         plugin="home/alex/.claude/token-optimizer", marketplace_install=False)


def _seed_statusline(home: Path, command: str) -> tuple[Path, dict]:
    sp = home / ".claude" / "settings.json"
    s = json.loads(sp.read_text())
    s.update({"theme": "dark", "env": {"FOO": "bar"}, "permissions": {"allow": ["Bash(ls:*)"]},
              "statusLine": {"type": "command", "command": command, "padding": 0}})
    sp.write_text(json.dumps(s, indent=2))
    return sp, s


def _sl_session(machine, h, command_fn, make_file=None):
    env, home, project, plugin = materialize(machine, h)
    command = command_fn(home=home, plugin=plugin)
    if make_file:
        target = Path(make_file.format(home=home, ver="5.13.49"))
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text("// some statusline\n")
    sp, before = _seed_statusline(home, command)
    transcript = transcript_for(machine, h, project)
    write_transcript(transcript, project)
    run_session(machine, h, env, project, transcript)
    return home, plugin, before, json.loads(sp.read_text())


def _assert_healed(home, plugin, before, after):
    cmd = after["statusLine"]["command"]
    path = re.search(r"'([^']*statusline\.js)'", cmd).group(1)
    assert Path(path).is_file(), cmd
    assert Path(path).resolve().is_relative_to((home / ".claude").resolve()), cmd
    assert cmd.startswith("node '") and cmd.endswith("'"), cmd
    # Every other key, and every other statusLine key, unchanged.
    # (SessionStart's own unrelated heals may ADD keys such as cleanupPeriodDays.)
    assert {k: after.get(k) for k in before if k != "statusLine"} == \
        {k: v for k, v in before.items() if k != "statusLine"}
    assert {k: v for k, v in after["statusLine"].items() if k != "command"} == \
        {k: v for k, v in before["statusLine"].items() if k != "command"}


@pytest.mark.parametrize("h", [HOSTS["cli"], SCRIPT_INSTALL], ids=["plugin_cache", "script_install"])
def test_claude_session_repoints_statusline_to_a_deleted_file(machine, h):
    home, plugin, before, after = _sl_session(
        machine, h, lambda home, plugin: f"node '{home}/old-clone/token-optimizer/{SL_JS}'")
    _assert_healed(home, plugin, before, after)


@pytest.mark.parametrize("command_fn,make_file", [
    # A dev clone of Token Optimizer that exists: the user's choice.
    (lambda home, plugin: f"node '{home}/dev/token-optimizer/{SL_JS}'", "{home}/dev/token-optimizer/" + SL_JS),
    # Another tool's status line.
    (lambda home, plugin: "npx -y ccstatusline@latest", None),
    # Someone else's statusline.js that happens to be gone.
    (lambda home, plugin: f"node '{home}/gone/other-tool/statusline.js'", None),
], ids=["dev_clone", "foreign_tool", "foreign_missing_js"])
def test_claude_session_leaves_other_statuslines_alone(machine, command_fn, make_file):
    home, plugin, before, after = _sl_session(machine, HOSTS["cli"], command_fn, make_file)
    assert {k: after.get(k) for k in before} == before


def _doctor(machine, h, command_fn, make_file=None):
    env, home, project, plugin = materialize(machine, h)
    if make_file:
        target = Path(make_file.format(home=home))
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text("// statusline\n")
    _seed_statusline(home, command_fn(home=home, plugin=plugin))
    measure = plugin / "skills" / "token-optimizer" / "scripts" / "measure.py"
    proc = subprocess.run([sys.executable, str(measure), "doctor"], env=env, cwd=str(project),
                          capture_output=True, text=True, timeout=120)
    return [l for l in proc.stdout.splitlines() if "Quality bar" in l]


def test_doctor_flags_a_status_line_running_a_missing_file(machine):
    lines = _doctor(machine, HOSTS["cli"], lambda home, plugin: f"node '{home}/old-clone/token-optimizer/{SL_JS}'")
    assert lines and "missing file" in lines[0] and "old-clone" in lines[0], lines


def test_doctor_names_another_token_optimizer_checkout(machine):
    lines = _doctor(machine, HOSTS["cli"], lambda home, plugin: f"node '{home}/dev/token-optimizer/{SL_JS}'",
                    "{home}/dev/token-optimizer/" + SL_JS)
    assert lines and "another Token Optimizer copy" in lines[0] and "/dev/token-optimizer/" in lines[0], lines
