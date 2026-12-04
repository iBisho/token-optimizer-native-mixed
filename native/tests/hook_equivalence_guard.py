"""Check the native PreToolUse refetch guard against hooks/run.py (Windows; run by CI).

`toidx hook run.py skills/token-optimizer/scripts/refetch_guard.py --quiet` answers an
mcp__ payload itself when it is certain of refetch_guard.refetch_guard()'s outcome
(native/toidx/rg_guard.go). This script runs each scenario twice, through
`python hooks/run.py ...` and through `toidx hook ...`, in fresh homes, and compares the
exit codes, stdout and a dump of the home (every SQLite table, every file), plus the path
toidx took ("guard-native", or "fast" when it handed the call to Python).

    python native/tests/hook_equivalence_guard.py path/to/toidx.exe
    python native/tests/hook_equivalence_guard.py --record native/toidx/testdata/guard
    python native/tests/hook_equivalence_guard.py --check native/toidx/testdata/guard

--record writes the golden fixtures TestGuardGolden replays (run.py side only);
--check re-records into a temp dir and fails when the committed ones are stale.

The driver (`Suite`, `main`) is shared with hook_equivalence_stop.py; the helpers (payload
masking, state dump, golden base) come from hook_equivalence.py.

Seeded clocks: a scenario's setup writes ISO timestamps / epoch seconds that the hook reads
relative to now. The recorder rewrites them in the snapshot as <isonow-N> / <epochnow-N>
(N seconds ago) so the Go replay can put the replay's own clock back in.
"""
import json
import os
import re
import subprocess
import sys
import tempfile
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_equivalence as he  # noqa: E402

sys.path.insert(0, str(he.REPO / "skills" / "token-optimizer" / "scripts"))

GUARD = "skills/token-optimizer/scripts/refetch_guard.py"
SID = "eq-guard"
ISO_UTC = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?\+00:00")
ISO_Z = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z")
ISO_NAIVE = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?![\d.Z+:<-])")
EPOCH = re.compile(r"\b\d{10}(?:\.\d+)?\b")
REL_WINDOW = 400 * 86400


class Suite:
    """One hook under test. scenarios() -> [(name, [stdin bytes], setup(home) or None,
    expected path, extra env or None)]."""

    def __init__(self, label, script_rel, script_args, fixture_dir, scenarios, native_path,
                 prep=None, state=None, settle=None, warm=None, env=None, pre=None):
        self.label = label
        self.script_rel = script_rel
        self.script_args = list(script_args)
        self.fixture_dir = Path(fixture_dir)
        self.scenarios = scenarios
        self.native_path = native_path
        self.prep = prep or he.shared_work
        self.state = state or he.dump_state
        self.settle = settle or (lambda home: None)
        self.warm = warm  # (stdin bytes, setup(home) or None): one run that warms the bytecode first
        self.env = dict(env or {})  # added to every run (e.g. the cold-compile gate off)
        # stdin of one run through Python in every fresh home, after its setup and before the scenario: a hook
        # whose first run in a home installs and measures things (SessionStart) is then compared in the state
        # a real install is in, not only on the first-run path that hands off.
        self.pre = pre

    def run_pre(self, root, home, env):
        """The suite's priming run through Python (never toidx), when it has one."""
        if self.pre is None:
            return
        subprocess.run(self.cmd(root), input=he.expand_home(self.pre, home), capture_output=True, env=env,
                       timeout=120)
        self.settle(home)

    def cmd(self, root):
        return [sys.executable, str(root / "hooks" / "run.py"), self.script_rel, *self.script_args]

    def toidx_cmd(self, toidx, root):
        return [str(toidx), "hook", str(root / "hooks" / "run.py"), self.script_rel, *self.script_args]


def clean_env():
    env = {k: v for k, v in os.environ.items() if not k.startswith(("TOKEN_OPTIMIZER", "CLAUDE", "PYTHON"))}
    env.update(TOKEN_OPTIMIZER_NO_PROC_SCAN="1")
    return env


def js(obj):
    return he.js(obj)


# ---- seeding helpers (used by the guard scenarios) -------------------------------------

def iso_ago(seconds):
    return (datetime.now(timezone.utc) - timedelta(seconds=seconds)).isoformat()


def fingerprint(tool, tool_input):
    from refetch_fingerprint import tool_fingerprint
    return tool_fingerprint(tool, tool_input)


def seed_archive(entries=(), files=None, sid=SID, reset_ago=None, raw_manifest=None, reset_raw=None):
    """A session archive: manifest.jsonl lines (dicts or raw strings), <id>.json files
    {id: response text or raw bytes}, and an optional context_reset_at marker (seconds
    ago, or raw text)."""
    def setup(home):
        d = home / "snap" / "tool-archive" / sid
        d.mkdir(parents=True, exist_ok=True)
        if raw_manifest is not None:
            (d / "manifest.jsonl").write_bytes(raw_manifest)
        elif entries:
            lines = [e if isinstance(e, str) else json.dumps(resolve_ago(e)) for e in entries]
            (d / "manifest.jsonl").write_bytes(("\n".join(lines) + "\n").encode("utf-8"))
        for key, body in (files or {}).items():
            data = body if isinstance(body, bytes) else json.dumps({"tool_name": "mcp__srv__fetch", "response": body}).encode()
            (d / f"{key}.json").write_bytes(data)
        if reset_ago is not None:
            (d / "context_reset_at").write_text(repr(time.time() - reset_ago), encoding="utf-8")
        elif reset_raw is not None:
            (d / "context_reset_at").write_text(reset_raw, encoding="utf-8")
    return setup


def ago_stamp(seconds, form=""):
    """A timestamp placeholder resolved when the scenario's setup runs ("" = ISO with +00:00,
    "Z" = Z suffix, "naive" = no offset): scenarios are built once, long before they run, so
    a clock read at build time would drift by the seconds the earlier scenarios took."""
    return f"@ago:{seconds}:{form}"


def resolve_ago(entry):
    stamp = entry.get("timestamp")
    if isinstance(stamp, str) and stamp.startswith("@ago:"):
        _, seconds, form = stamp.split(":")
        text = iso_ago(int(seconds))
        text = text.replace("+00:00", "Z") if form == "Z" else text.replace("+00:00", "") if form == "naive" else text
        entry = dict(entry, timestamp=text)
    return entry


def manifest_entry(tool, tool_input, key, ago=30, tokens=500, **extra):
    return dict({"tool_name": tool, "tool_use_id": key, "args_hash": fingerprint(tool, tool_input), "chars": 9000,
                 "original_chars": 9000, "tokens_est": tokens, "truncated": False, "timestamp": ago_stamp(ago),
                 "archived_from": "PostToolUse"}, **extra)


# ---- the snapshot with relative clocks ---------------------------------------------------

def rel_clocks(entries, now):
    """Seeded ISO timestamps and context_reset_at epochs -> <isonow-N> / <epochnow-N>."""
    def iso(m):
        try:
            v = datetime.fromisoformat(m.group(0)).timestamp()
        except ValueError:
            return m.group(0)
        if not now - REL_WINDOW <= v <= now + 86400:
            return m.group(0)
        return f"<isonow-{round(now - v)}>"

    def iso_form(form):
        # manifest timestamps written with a Z suffix or without any offset (UTC wall time)
        def sub(m):
            s = m.group(0)
            try:
                v = datetime.fromisoformat(s[:-1] + "+00:00" if form == "Z" else s + "+00:00").timestamp()
            except ValueError:
                return s
            if not now - REL_WINDOW <= v <= now + 86400:
                return s
            return f"<isonow{form}-{round(now - v)}>"
        return sub

    def epoch(m):
        v = float(m.group(0))
        if not now - REL_WINDOW <= v <= now + 86400:
            return m.group(0)
        return f"<epochnow-{round(now - v)}>"

    for e in entries:
        text = e.get("text")
        if e.get("kind") != "file" or text is None:
            continue
        text = ISO_UTC.sub(iso, text)
        if e["path"].endswith("manifest.jsonl"):
            text = ISO_Z.sub(iso_form("Z"), text)
            text = ISO_NAIVE.sub(iso_form("naive"), text)
        if e["path"].endswith("context_reset_at"):
            text = EPOCH.sub(epoch, text)
        e["text"] = text
    return entries


# ---- record / check ----------------------------------------------------------------------

def record_fixtures(suite, outdir):
    base = he.golden_prepare()
    root = he.build_root(base)
    clean = clean_env()
    work = suite.prep(base)
    hash_masks = he.golden_hash_masks(work)
    outdir.mkdir(parents=True, exist_ok=True)
    for old in outdir.glob("*.json"):
        old.unlink()
    (outdir / "_work.json").write_bytes((json.dumps(
        {"mtime_ns": he.WORK_MTIME_NS,
         "files": {p.name: he.fx_bytes(p.read_bytes(), {}) for p in sorted(work.iterdir()) if p.is_file()}}, indent=1)
        + "\n").encode())
    if suite.warm:
        # one warm-up run so the bytecode of the hook is cached before the first recording
        warm_home = base / "home"
        (warm_home / "snap").mkdir(parents=True)
        if suite.warm[1]:
            suite.warm[1](warm_home)
        subprocess.run(suite.cmd(root), input=he.expand_home(suite.warm[0], warm_home), capture_output=True,
                       timeout=120, env=dict(clean, USERPROFILE=str(warm_home), HOME=str(warm_home),
                                             TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(warm_home / "snap"),
                                             CLAUDE_PLUGIN_ROOT=str(root), **suite.env))
        suite.settle(warm_home)
    slugs = set()
    for name, stdins, setup, expected, extra in suite.scenarios():
        home = base / "home"
        roots = {"home": home, "work": work, "plugin": root}
        for attempt in range(1, 4):
            he.golden_rmchild(base, "home")
            (home / "snap").mkdir(parents=True)
            env = dict(clean, USERPROFILE=str(home), HOME=str(home), TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"),
                       CLAUDE_PLUGIN_ROOT=str(root), **dict(suite.env, **(extra or {})))
            if setup:
                setup(home)
            suite.run_pre(root, home, env)
            now = time.time()
            pre = rel_clocks(he.fx_snapshot(home, roots, now), now)
            codes, outs, notices = [], [], []
            for stdin in stdins:
                proc = subprocess.run(suite.cmd(root), input=he.expand_home(stdin, home), capture_output=True,
                                      env=env, timeout=120)
                codes.append(proc.returncode)
                outs.append(he.fx_bytes(proc.stdout.replace(b"\r\n", b"\n"), roots))
                notices += he.budget_notices(proc.stderr)
                suite.settle(home)
            state = suite.state(home)
            he.golden_mask_columns(state, home)
            state = he.golden_mask_hashes(he.fx_mask_tree(state, roots), hash_masks)
            state["files"] = sorted(state["files"])
            state["db"] = dict(sorted(state["db"].items()))
            if not notices:
                break
            print(f"retry {name} (try {attempt}): " + " | ".join(notices))
        else:
            raise SystemExit(f"recording {name}: a runner budget notice in 3 tries")
        slug = re.sub(r"[^a-z0-9]+", "-", name.lower()).strip("-")
        while slug in slugs:
            slug += "-x"
        slugs.add(slug)
        fixture = {"name": name, "golden_base": 2, "expected_path": expected, "env": extra or {},
                   "payloads": [he.fx_bytes(he.expand_home(s, home), roots) for s in stdins], "pre": pre,
                   "codes": codes, "stdouts": outs, "state": state}
        text = json.dumps(fixture, indent=1, ensure_ascii=False)
        fixture["windows_only"] = sys.platform == "win32" and any(
            mark in text for mark in ("<work", "<home", "<plugin", "<measure>", "\\r\\n", "\\\\"))
        (outdir / f"{slug}.json").write_bytes((json.dumps(fixture, indent=1, ensure_ascii=False) + "\n").encode())
        print(f"recorded {slug}: path={expected}")
    for child in he.GOLDEN_CHILDREN:
        he.golden_rmchild(base, child)
    return 0


def check_fixtures(suite, committed, fresh=None):
    if fresh is None:
        fresh = Path(tempfile.mkdtemp()).resolve() / suite.label
        record_fixtures(suite, fresh)
    names = sorted({p.name for p in committed.glob("*.json")} | {p.name for p in fresh.glob("*.json")})
    stale = []
    for n in names:
        a, b = committed / n, fresh / n
        if not a.exists() or not b.exists() or json.loads(a.read_bytes()) != json.loads(b.read_bytes()):
            stale.append(n)
    for n in stale:
        print(f"STALE {n}")
    print("fixtures up to date" if not stale else
          f"{len(stale)} stale fixture(s): regenerate with python native/tests/{Path(sys.argv[0]).name} --record {committed}")
    return 1 if stale else 0


# ---- run.py vs toidx ---------------------------------------------------------------------

def compare(suite, toidx):
    """Every scenario through run.py and through toidx: same exit codes, stdout and home state."""
    base = Path(tempfile.mkdtemp()).resolve()
    root = he.build_root(base)
    out = base / "probe.json"
    trace = base / "trace.txt"
    clean = clean_env()
    clean.update(TOIDX_HOOK_TRACE=str(trace))
    suite.prep(base)
    counter = [0]
    why = []

    def env_for(setup, extra):
        counter[0] += 1
        home = base / f"{suite.label}-home-{counter[0]}"
        (home / "snap").mkdir(parents=True)
        env = dict(clean, USERPROFILE=str(home), HOME=str(home), TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"),
                   CLAUDE_PLUGIN_ROOT=str(root), **dict(suite.env, **(extra or {})))
        he.record(home, env)
        if setup:
            setup(home)
        suite.run_pre(root, home, env)
        return home, env

    def mask(data, home):
        for s in (str(home), json.dumps(str(home))[1:-1]):
            data = data.replace(s.encode(), b"<home>")
        return data

    def handoffs(home):
        """The hand-off log lines toidx wrote in this home ("HH:MM:SS reason"): why a run took the Python path."""
        lines = []
        for log in sorted((home / ".cache" / "token-optimizer" / "native-hook").glob("*-handoffs-*.log")):
            lines += [f"{log.name.split('-handoffs-')[0]}: {ln.strip()}"
                      for ln in log.read_text(encoding="utf-8", errors="replace").splitlines() if ln.strip()]
        return lines

    def both(stdins, setup, extra):
        results, taken = [], "?"
        why[:] = []
        for cmd in (suite.cmd(root), suite.toidx_cmd(toidx, root)):
            home, env = env_for(setup, extra)
            codes, outs, errs = [], [], []
            for stdin in stdins:
                if trace.exists():
                    trace.unlink()
                code, stdout, _seen = he.run(cmd, env, out, he.expand_home(stdin, home), errs)
                codes.append(code)
                outs.append(mask(stdout, home))
                taken = trace.read_text().strip() if trace.exists() else "?"
                suite.settle(home)
            results.append((codes, outs, suite.state(home), any(he.timing_cut(e) for e in errs)))
            why[:] = handoffs(home)  # the toidx run is the second: its home's log is what stays
        return results[0], results[1], taken

    if suite.warm:
        both([suite.warm[0]], suite.warm[1], None)
    failures = 0
    for name, stdins, setup, expected, extra in suite.scenarios():
        for _attempt in range(3):
            a, b, taken = both(stdins, setup, extra)
            same = a[:3] == b[:3] and taken == expected
            if same or a[3] or b[3]:
                break
        failures += not same
        print(f"{'ok  ' if same else 'DIFF'} {suite.label} {name}: path={taken} stdout={sum(len(o) for o in a[1])}B")
        if why and taken != suite.native_path:
            print("   hand-off reasons:", " | ".join(why))
        if not same:
            print("   expected path:", expected)
            he.show_state_diff(a[:3], b[:3])
    return failures


def main(suite):
    sys.stdout.reconfigure(line_buffering=True)
    if len(sys.argv) >= 3 and sys.argv[1] == "--record":
        return record_fixtures(suite, Path(sys.argv[2]).resolve())
    if len(sys.argv) >= 3 and sys.argv[1] == "--check":
        return check_fixtures(suite, Path(sys.argv[2]).resolve(),
                              Path(sys.argv[3]).resolve() if len(sys.argv) > 3 else None)
    failures = compare(suite, Path(sys.argv[1]).resolve())
    print("OK" if not failures else f"FAILED ({failures})")
    return 1 if failures else 0


# ---- the guard's scenarios ----------------------------------------------------------------

FETCH = "mcp__srv__fetch"
ARGS = {"q": "weather in Zürich", "n": 3}


def guard_payload(tool=FETCH, tool_input=None, sid=SID, **top):
    payload = {"hook_event_name": "PreToolUse", "tool_name": tool, "session_id": sid, "tool_use_id": "toolu_new",
               "tool_input": ARGS if tool_input is None else tool_input}
    payload.update(top)
    return js(payload)


def guard_scenarios():
    """(name, [stdin bytes, ...], setup(home) or None, path toidx must take, extra env or None)"""
    out = []

    def one(name, stdin, expected, setup=None, env=None):
        out.append((name, stdin if isinstance(stdin, list) else [stdin], setup, expected, env))

    native, fast = "guard-native", "fast"
    entry = manifest_entry(FETCH, ARGS, "toolu_old")
    files = {"toolu_old": "the archived result"}
    # allow
    one("allow: no archive", guard_payload(), native)
    one("allow: empty payload", b"{}", native)
    one("allow: native tool", guard_payload("Bash", {"command": "ls"}), native)
    one("allow: no tool name", js({"session_id": SID}), native)
    one("allow: live-state tool", guard_payload("mcp__claude-in-chrome__navigate", ARGS), native,
        seed_archive([manifest_entry("mcp__claude-in-chrome__navigate", ARGS, "toolu_old")], files))
    one("allow: recovery tool", guard_payload("mcp__srv__headroom_retrieve", ARGS), native,
        seed_archive([manifest_entry("mcp__srv__headroom_retrieve", ARGS, "toolu_old")], files))
    one("allow: other arguments", guard_payload(tool_input={"q": "other"}), native, seed_archive([entry], files))
    one("allow: other tool", guard_payload("mcp__srv__other"), native, seed_archive([entry], files))
    one("allow: other session", guard_payload(sid="eq-other"), native, seed_archive([entry], files))
    one("allow: no session id", guard_payload(sid=""), native, seed_archive([entry], files))
    one("allow: invalid session id", guard_payload(sid="bad id"), native)
    one("allow: window passed", guard_payload(), native,
        seed_archive([manifest_entry(FETCH, ARGS, "toolu_old", ago=900)], files))
    one("allow: archived before the context reset", guard_payload(), native,
        seed_archive([manifest_entry(FETCH, ARGS, "toolu_old", ago=60)], files, reset_ago=10))
    one("deny: reset marker that is not a number", guard_payload(), native,
        seed_archive([entry], files, reset_raw="not a number\n"))
    one("allow: archive file missing", guard_payload(), native, seed_archive([entry], {}))
    one("allow: archive file without a response", guard_payload(), native,
        seed_archive([entry], {"toolu_old": json.dumps({"response": ""}).encode()}))
    one("allow: archive file that is not json", guard_payload(), native,
        seed_archive([entry], {"toolu_old": b"{not json"}))
    one("allow: an array as the newest manifest entry", guard_payload(), native,
        seed_archive([entry, "[1, 2]"], files))
    one("deny: junk and blank lines in the manifest", guard_payload(), native,
        seed_archive(["not json", entry, "", "  "], files))
    # (a manifest that is not UTF-8 is covered by TestRgManifestShapes: hook_equivalence.dump_state
    # decodes every tool-archive file as UTF-8, so such a file cannot be dumped here)
    one("allow: no timestamp", guard_payload(), native,
        seed_archive([dict(entry, timestamp=None)], files))
    one("allow: tokens_est that is a list", guard_payload(), native,
        seed_archive([dict(entry, tokens_est=[1])], files))
    one("allow: window env 0", guard_payload(), native, seed_archive([entry], files),
        env={"TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS": "0"})
    one("allow: window env shorter than the age", guard_payload(), native,
        seed_archive([manifest_entry(FETCH, ARGS, "toolu_old", ago=100)], files),
        env={"TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS": "50"})
    # deny
    one("deny: exact duplicate", guard_payload(), native, seed_archive([entry], files))
    one("deny: key order of the arguments does not matter", guard_payload(tool_input={"n": 3, "q": "weather in Zürich"}),
        native, seed_archive([entry], files))
    one("deny: newest of two matching entries", guard_payload(), native,
        seed_archive([manifest_entry(FETCH, ARGS, "toolu_a", ago=60), manifest_entry(FETCH, ARGS, "toolu_b", ago=20)],
                     {"toolu_a": "a", "toolu_b": "b"}))
    one("deny: the newest archive file is gone, an older one serves", guard_payload(), native,
        seed_archive([manifest_entry(FETCH, ARGS, "toolu_a", ago=60), manifest_entry(FETCH, ARGS, "toolu_b", ago=20)],
                     {"toolu_a": "a"}))
    one("deny: no tokens_est, no savings row", guard_payload(), native,
        seed_archive([{k: v for k, v in entry.items() if k != "tokens_est"}], files))
    one("deny: reset before the archive", guard_payload(), native, seed_archive([entry], files, reset_ago=500))
    one("deny: tokens_est as text", guard_payload(), native, seed_archive([dict(entry, tokens_est="42")], files))
    one("deny: tokens_est as a float", guard_payload(), native, seed_archive([dict(entry, tokens_est=12.9)], files))
    one("deny: non-ascii tool name", guard_payload("mcp__srv__fétch", ARGS), native,
        seed_archive([manifest_entry("mcp__srv__fétch", ARGS, "toolu_old")], files))
    one("deny: Z suffix and fractions in the timestamp", guard_payload(), native,
        seed_archive([dict(entry, timestamp=ago_stamp(30, "Z"))], files))
    one("deny: cost per mtok from the environment", guard_payload(), native, seed_archive([entry], files),
        env={"TOKEN_OPTIMIZER_COST_PER_MTOK": "12.5"})
    # hand-offs
    one("hand-off: naive timestamp", guard_payload(), fast,
        seed_archive([dict(entry, timestamp=ago_stamp(30, "naive"))], files))
    one("hand-off: tool id with odd characters", guard_payload(), fast,
        seed_archive([dict(entry, tool_use_id="toolu old")], files))
    one("hand-off: user live-state list", guard_payload(), fast, seed_archive([entry], files),
        env={"TOKEN_OPTIMIZER_LIVE_STATE_TOOLS": "mcp__other__*"})
    one("hand-off: debug output", guard_payload(), fast, None, env={"TOKEN_OPTIMIZER_DEBUG": "1"})
    one("hand-off: payload is a list", b"[1, 2]", fast)
    one("hand-off: tool name that is not text", js({"tool_name": ["mcp__x__y"], "session_id": SID}), fast)
    return out


def main_guard():
    suite = Suite("guard", GUARD, ["--quiet"], he.REPO / "native" / "toidx" / "testdata" / "guard",
                  guard_scenarios, "guard-native", warm=(guard_payload(), None))
    return main(suite)


if __name__ == "__main__":
    sys.exit(main_guard())
