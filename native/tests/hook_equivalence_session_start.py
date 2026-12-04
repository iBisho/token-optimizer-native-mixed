"""Check the native SessionStart hook against hooks/run.py (Windows; run by CI).

`toidx hook run.py hooks/sessionstart_runner.py` answers a SessionStart payload itself when
it is certain of sessionstart_runner.main()'s outcome (native/toidx/ss_*.go): the consent
gate, ensure-health, the setup-budget observation, quality-cache --force, compact-restore
(compact starts and the new-session pointer), the clear-compacted bookkeeping, the code map
hint and the model-routing default, folded into one JSON envelope. This script runs each
scenario twice, through `python hooks/run.py ...` and through `toidx hook ...`, in fresh
homes, and compares the exit codes, stdout and a dump of the home, plus the path toidx took
("sessionstart-native", or "fast" when it handed the call to Python).

    python native/tests/hook_equivalence_session_start.py path/to/toidx.exe
    python native/tests/hook_equivalence_session_start.py --record native/toidx/testdata/session-start
    python native/tests/hook_equivalence_session_start.py --check native/toidx/testdata/session-start

The harness runs with TOKEN_OPTIMIZER_SNAPSHOT_DIR set, which makes the daemon steps
(_daemon_snapshot_sandboxed) no-ops: the daemon's logic is covered by Go unit tests. The state
dump keeps settings.json, CLAUDE.md and the config files as masked text (clocks, epochs and
the home path replaced) instead of their size, so a wrong write shows up.

The driver (record / check / compare) and the helpers come from hook_equivalence_guard.py
and hook_equivalence.py.
"""
import json
import re
import sys
from datetime import datetime, timezone
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_equivalence as he  # noqa: E402
import hook_equivalence_guard as hg  # noqa: E402

SESSION_START = "hooks/sessionstart_runner.py"
SID = "eq-session-start-1"
CONFIG_REL = Path(".claude") / "token-optimizer" / "config.json"
SETTINGS_REL = Path(".claude") / "settings.json"
CLAUDE_MD_REL = Path(".claude") / "CLAUDE.md"

LINES = [
    {"type": "user", "uuid": "u1", "message": {"content": "Port the session start hook. You must keep output identical."}},
    {"type": "assistant", "uuid": "a1", "message": {"content": [
        {"type": "text", "text": "I decided to port it because speed matters."},
        {"type": "tool_use", "id": "t1", "name": "Edit", "input": {"file_path": "C:/x/a.go"}}]}},
    {"type": "user", "uuid": "u2", "message": {"content": "Now run the tests please"}},
]
CACHE = {"score": 60.5, "grade": "C", "measured": True, "model": "opus", "topic": "ports", "fill_pct": 45.0,
         "model_context_window": 1000000, "signals": {"a": 90.0, "b": 12},
         "breakdown": {"context_fill_degradation": {"fill_pct": 45.0, "model_context_window": 1000000}}}
SETTINGS = {"permissions": {"allow": ["Bash(ls)"]}, "env": {"FOO": "1"}, "cleanupPeriodDays": 30}
SETTINGS_NO_CLEANUP = {"permissions": {"allow": ["Bash(ls)"]}, "env": {"FOO": "1"}}
CLAUDE_MD = "# My notes\n\nAlways answer briefly.\n"


def seed(sid=SID, lines=LINES, cache=CACHE, settings=SETTINGS, config=None, claude_md=None, project=False):
    """Transcript under <claude home>/projects, its quality cache, settings.json, the consent
    config, a global CLAUDE.md and an optional project directory with Python files."""
    def setup(home):
        # A real install has run its structural tick: a baseline and a fresh history row (the tick runs again
        # only after six hours). An empty home has no rows, so Python re-measures the whole setup on every
        # start, and native (which does not port measure_components yet) would hand off every time.
        snap = home / "snap"
        snap.mkdir(parents=True, exist_ok=True)
        stamp = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S+00:00")
        (snap / "structural_baseline.json").write_bytes(
            json.dumps({"schema": 1, "ts": stamp, "components": {}}).encode("utf-8"))
        (snap / "prefix_history.jsonl").write_bytes(
            (json.dumps({"schema": 1, "ts": stamp, "hash": "0" * 16, "components": {}}) + "\n").encode("utf-8"))
        if lines is not None:
            proj = home / ".claude" / "projects" / "proj1"
            proj.mkdir(parents=True, exist_ok=True)
            (proj / f"{sid}.jsonl").write_bytes(("\n".join(json.dumps(l) for l in lines) + "\n").encode("utf-8"))
        if cache is not None:
            d = home / ".claude" / "token-optimizer"
            d.mkdir(parents=True, exist_ok=True)
            (d / f"quality-cache-{sid}.json").write_bytes(json.dumps(cache).encode("utf-8"))
        if settings is not None:
            p = home / SETTINGS_REL
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_bytes(json.dumps(settings, indent=2).encode("utf-8"))
        if config is not None:
            p = home / CONFIG_REL
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_bytes(json.dumps(config, indent=2).encode("utf-8"))
        if claude_md is not None:
            p = home / CLAUDE_MD_REL
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_bytes(claude_md.encode("utf-8"))
        if project:
            d = home / "proj"
            (d / "pkg").mkdir(parents=True, exist_ok=True)
            for i in range(6):
                (d / "pkg" / f"mod_{i}.py").write_bytes(f"def f{i}(x):\n    return x + {i}\n".encode("utf-8"))
    return setup


def payload(source="startup", sid=SID, event="SessionStart", cwd="<home:json>", **extra):
    p = {"session_id": sid, "transcript_path": f"<home:json>/.claude/projects/proj1/{sid}.jsonl",
         "cwd": cwd, "hook_event_name": event, "source": source, "model": "claude-opus-4"}
    p.update(extra)
    if source is None:
        del p["source"]
    return he.js(p)


CONSENT_GIVEN = {"v5_welcome_shown": True, "enterprise_consent_shown": True}
CONSENT_WITHHELD = {"v5_welcome_shown": False, "enterprise_consent_shown": False}


def scenarios():
    """(name, [stdin bytes, ...], setup(home) or None, path toidx must take, extra env or None)"""
    out = []

    def one(name, stdin, expected, setup=None, env=None):
        out.append((name, stdin if isinstance(stdin, list) else [stdin], setup, expected, env))

    native, fast = "sessionstart-native", "fast"
    # normal starts
    one("startup: fresh home", payload(), native, seed())
    one("startup: consent given, settings and transcript", payload(), native, seed(config=CONSENT_GIVEN))
    one("startup: settings without cleanupPeriodDays", payload(), native,
        seed(settings=SETTINGS_NO_CLEANUP, config=CONSENT_GIVEN))
    one("startup: no settings.json", payload(), native, seed(settings=None))
    one("startup: no source field counts as startup", payload(source=None), native, seed())
    one("startup: no transcript, no quality cache", payload(), native, seed(lines=None, cache=None))
    one("startup: a Python project in the cwd", payload(cwd="<home:json>/proj"), native, seed(project=True))
    one("startup: global CLAUDE.md with notes", payload(), native, seed(claude_md=CLAUDE_MD))
    one("startup: two starts in a row", [payload(), payload()], native, seed())
    one("resume: same session again", payload(source="resume"), native, seed())
    one("clear: context emptied", payload(source="clear"), native, seed())
    one("compact: context compacted", payload(source="compact"), native, seed())
    one("compact: the is_compact flag", payload(source="startup", is_compact=True), native, seed())
    one("compact then startup", [payload(source="compact"), payload()], native, seed())
    # features switched off
    one("routing off in the environment", payload(), native, seed(), env={"TOKEN_OPTIMIZER_ROUTING": "0"})
    one("code map off in the environment", payload(cwd="<home:json>/proj"), native, seed(project=True),
        env={"TOKEN_OPTIMIZER_CODEMAP": "0"})
    # consent withheld: only ensure-health runs
    one("consent withheld", payload(), native, seed(config=CONSENT_WITHHELD))
    one("consent withheld on a compact start", payload(source="compact"), native, seed(config=CONSENT_WITHHELD))
    # session ids
    one("odd session id", payload(sid="odd id/with:chars"), native, seed())
    one("short session id has no markers", payload(sid="ab"), native, seed(sid="ab"))
    # hand-offs
    one("empty object payload", b"{}", native, seed())
    one("empty stdin", b"", native, seed())
    one("hand-off: payload is a list", b"[1]", fast, seed())
    one("hand-off: source that is not text", payload(source=5), fast, seed())
    one("hand-off: session id that is not text", payload(sid=7), fast, seed())
    return out


MASK_ISO = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:[+-]\d\d:?\d\d|Z)?")
MASK_MS = re.compile(r"\b1\d{12}\b")
MASK_EPOCH = re.compile(r"\b1\d{9}(?:\.\d+)?\b")
CONTENT = [re.compile(p) for p in (
    r"^\.claude/settings\.json$", r"^\.claude/CLAUDE\.md$", r"^\.claude/token-optimizer/config\.json$",
    r"^snap/config/[^/]+\.json$")]


def mask_text(text, home):
    text = text.replace("\r\n", "\n")
    for s in (json.dumps(str(home))[1:-1], str(home)):
        text = text.replace(s, "<home>")
    text = MASK_ISO.sub("<iso>", text)
    text = MASK_MS.sub("<ms>", text)
    return MASK_EPOCH.sub("<epoch>", text)


# The other JSON files under snap/ (subagent cache state, usage recommendations, the baseline snapshot...) carry
# clocks and measured numbers whose digit count varies from run to run (a float without its trailing zeros), so
# their size differs by a byte between two identical runs. They are compared by shape: masked text with every run of
# digits collapsed.
SHAPE = re.compile(r"^snap/.*\.jsonl?$")
DIGITS = re.compile(r"[0-9]+")


def ss_state(home):
    """dump_state, with the files a SessionStart writes as masked text instead of their size."""
    state = he.dump_state(home)
    fixed = []
    for name, value in state["files"]:
        if any(rx.match(name) for rx in CONTENT):
            value = mask_text((home / name).read_bytes().decode("utf-8", "replace"), home)
        elif SHAPE.match(name):
            value = DIGITS.sub("#", mask_text((home / name).read_bytes().decode("utf-8", "replace"), home))
        fixed.append((name, value))
    state["files"] = fixed
    return state


def prep(base):
    return he.shared_work(base)


def main_session_start():
    # sessionstart_runner imports measure.py; a cold bytecode cache would make module_runner give up after 7 s
    # (TOKEN_OPTIMIZER_COLD_COMPILE_WAIT_S < 0 compiles inline instead), so one warm-up run goes first.
    suite = hg.Suite("session-start", SESSION_START, [],
                     he.REPO / "native" / "toidx" / "testdata" / "session-start", scenarios, "sessionstart-native",
                     prep=prep, state=ss_state, warm=(payload(), seed()),
                     # A home's first SessionStart installs hooks, measures the baseline and starts the throttles that a
                     # real install already has; native hands that run to Python. One Python start in the same home
                     # first (another session id) brings it to the steady state the native path is compared in.
                     pre=payload(sid="eq-session-start-pre"),
                     env={"TOKEN_OPTIMIZER_COLD_COMPILE_WAIT_S": "-1", "TOKEN_OPTIMIZER_NATIVE_SESSIONSTART": "1"})
    return hg.main(suite)


if __name__ == "__main__":
    sys.exit(main_session_start())
