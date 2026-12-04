"""Check the native compaction hooks against hooks/run.py (Windows; run by CI).

`toidx hook run.py <script> <args>` answers the compaction hooks of hooks/hooks.json itself when it
is certain of the Python outcome (native/toidx/pc_*.go). Five suites, one per command:

    capture   PreCompact   measure.py compact-capture --trigger auto --quiet      (pc_capture.go)
    failure   StopFailure  measure.py compact-capture --trigger stop-failure --quiet
    dynamic   PreCompact   measure.py dynamic-compact-instructions --quiet        (pc_dynamic.go)
    clear     PreCompact   read_cache.py --clear --quiet (also CwdChanged)        (pc_clear.go)
    post      PostCompact  measure.py quality-cache --force --quiet               (pc_post.go)

Each scenario runs twice, through `python hooks/run.py ...` and through `toidx hook ...`, in fresh
homes; the exit codes, stdout and a dump of the home (every SQLite table, every file) are compared,
plus the path toidx took ("compact-native", or "fast" when it handed the call to Python).

    python native/tests/hook_equivalence_compact.py path/to/toidx.exe
    python native/tests/hook_equivalence_compact.py --record native/toidx/testdata/compact
    python native/tests/hook_equivalence_compact.py --check native/toidx/testdata/compact [fresh dir]

--record writes the golden fixtures TestCompactGolden replays (run.py side only), one directory per
suite under the given one; --check re-records into a temp dir and fails when the committed ones are
stale. The driver (`Suite`, record / check / compare) and the helpers come from
hook_equivalence_guard.py and hook_equivalence.py.

The state dump keeps each quality cache as parsed JSON (key order kept) with the clocks masked:
a number within 400 days of now becomes <epoch>, an ISO time <iso>, progressive_capture_ms 0, and a
checkpoint file name <ck>/<sid>-<ts>-u<id>[-trigger].md (the same walk is cache_text in Go's
pc_golden_test.go).
"""
import json
import os
import re
import subprocess
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_equivalence as he  # noqa: E402
import hook_equivalence_guard as hg  # noqa: E402

MEASURE = "skills/token-optimizer/scripts/measure.py"
READ_CACHE = "skills/token-optimizer/scripts/read_cache.py"
FIXTURES = he.REPO / "native" / "toidx" / "testdata" / "compact"
NATIVE = "compact-native"
SID = "eq-compact-1"
CACHE_RE = re.compile(r"^\.claude/token-optimizer/quality-cache-.*\.json$")
ISO_RE = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:[+-]\d\d:?\d\d|Z)?")
CK_TS = re.compile(r"\d{8}-\d{6}-u[0-9a-f]{16}")
EPOCH_WINDOW = 400 * 86400
SUITE_ENV = {"TOKEN_OPTIMIZER_COLD_COMPILE_WAIT_S": "-1", "TOKEN_OPTIMIZER_HOOK_BUDGET_MS": "120000"}

LINES = [
    {"type": "user", "uuid": "u1", "message": {"content": "Port the compaction hooks. You must keep output identical."}},
    {"type": "assistant", "uuid": "a1", "message": {"content": [
        {"type": "text", "text": "I decided to port them because speed matters."},
        {"type": "tool_use", "id": "t1", "name": "Edit", "input": {"file_path": "C:/x/a.go"}}]}},
    {"type": "user", "uuid": "u2", "message": {"content": "Now run the tests please"}},
]
RICH = LINES + [
    {"type": "assistant", "uuid": "a2", "message": {"content": [
        {"type": "tool_use", "id": "t2", "name": "TodoWrite", "input": {"todos": [
            {"content": "Write the harness", "status": "in_progress", "activeForm": "Writing the harness"},
            {"content": "Run it in CI", "status": "pending", "activeForm": "Running it in CI"}]}},
        {"type": "tool_use", "id": "t3", "name": "Read", "input": {"file_path": "C:/x/b.go"}}]}},
    {"type": "user", "uuid": "u3", "message": {"content": [
        {"type": "tool_result", "tool_use_id": "t3", "is_error": True, "content": "Error: file not found"}]}},
    {"type": "assistant", "uuid": "a3", "message": {"content": [
        {"type": "text", "text": "I will fix the path. The next step is to rerun the build."}]}},
]
CACHE = {"score": 60.5, "grade": "C", "measured": True, "model": "opus", "topic": "ports", "fill_pct": 45.0,
         "model_context_window": 1000000, "signals": {"a": 90.0, "b": 12},
         "breakdown": {"context_fill_degradation": {"fill_pct": 45.0, "model_context_window": 1000000}}}


def qdir(home):
    d = home / ".claude" / "token-optimizer"
    d.mkdir(parents=True, exist_ok=True)
    return d


def seed(sid=SID, lines=LINES, cache=CACHE, extra=None, boundary_ago=None):
    """The session's transcript under <claude home>/projects and its quality cache. boundary_ago:
    a compact_boundary row that many seconds old, appended to the transcript (its ISO +00:00 time is
    recorded as <isonow-N>, see hook_equivalence_guard.rel_clocks). No clock-relative value goes into
    the cache: a recording must not differ from the next one."""
    def setup(home):
        if lines is not None:
            proj = home / ".claude" / "projects" / "proj1"
            proj.mkdir(parents=True, exist_ok=True)
            rows = [json.dumps(r) for r in lines]
            if boundary_ago is not None:
                rows.append(json.dumps({"type": "system", "subtype": "compact_boundary",
                                        "timestamp": hg.iso_ago(boundary_ago)}))
            (proj / f"{sid}.jsonl").write_bytes(("\n".join(rows) + "\n").encode("utf-8"))
        if cache is not None:
            raw = cache if isinstance(cache, bytes) else json.dumps(dict(cache, **(extra or {}))).encode("utf-8")
            (qdir(home) / f"quality-cache-{sid}.json").write_bytes(raw)
    return setup


def combine(*setups):
    def go(home):
        for s in setups:
            s(home)
    return go


def checkpoint(sid, body, sidecar=None, age_min=300, stamp="20261201-120000", trigger="stop"):
    """A checkpoint of session sid (and its sidecar) in the checkpoint dir."""
    def setup(home):
        d = qdir(home) / "checkpoints"
        d.mkdir(parents=True, exist_ok=True)
        md = d / f"{sid}-{stamp}-u0123456789abcdef-{trigger}.md"
        md.write_text(body, encoding="utf-8")
        stamp_s = time.time() - age_min * 60
        os.utime(md, (stamp_s, stamp_s))
        if sidecar is not None:
            js = md.with_suffix(".json")
            js.write_text(json.dumps(sidecar), encoding="utf-8")
            os.utime(js, (stamp_s, stamp_s))
    return setup


SEED_CODE = '''import json, sys
from pathlib import Path
sys.path.insert(0, sys.argv[1])
from session_store import SessionStore
spec = json.loads(sys.argv[3])
store = SessionStore(sys.argv[2], snapshot_dir=Path(sys.argv[4]))
conn = store._connect()
for path, reads, tokens, access in spec.get("files", []):
    conn.execute("INSERT INTO file_reads (file_path, mtime_ns, size_bytes, tokens_est, read_count, last_access)"
                 " VALUES (?, 1, 2, ?, ?, ?)", (path, tokens, reads, access))
for path, content in spec.get("cached", []):
    conn.execute("INSERT INTO cached_content (file_path, content, content_hash, cached_at) VALUES (?, ?, 'h', 1.5)",
                 (path, content))
for uid, tool, cmd, tokens in spec.get("outputs", []):
    conn.execute("INSERT INTO tool_outputs (tool_use_id, tool_name, tool_type, command_or_path, output_hash,"
                 " output_chars, output_tokens_est, timestamp) VALUES (?, ?, 'bash', ?, 'h', ?, ?, 1.0)",
                 (uid, tool, cmd, tokens * 4, tokens))
for uid, tool, summary, ts in spec.get("intel", []):
    conn.execute("INSERT INTO context_intel_events (tool_name, tool_use_id, summary, output_chars, timestamp)"
                 " VALUES (?, ?, ?, 10, ?)", (tool, uid, summary, ts))
for key, value in spec.get("meta", {}).items():
    conn.execute("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", (key, value))
conn.commit()
store.close()
'''


def store(sid=SID, **spec):
    """The session's SessionStore, created by session_store.py itself (the real schema) and filled
    with spec: files [(path, reads, tokens, last_access)], cached [(path, content)], outputs
    [(tool_use_id, tool, command, tokens)], intel [(tool_use_id, tool, summary, timestamp)] and
    meta {key: value}."""
    def setup(home):
        env = hg.clean_env()
        env.update(USERPROFILE=str(home), HOME=str(home), TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"))
        data = {"files": spec.get("files", []), "cached": spec.get("cached", []),
                "outputs": spec.get("outputs", []), "meta": spec.get("meta", {}),
                "intel": [[u, t, s, ts] for u, t, s, ts in spec.get("intel", [])]}
        subprocess.run([sys.executable, "-c", SEED_CODE, str(he.SHARED["scripts"]), sid, json.dumps(data),
                        str(home / "snap")], env=env, check=True, capture_output=True, timeout=120)
    return setup


def sha(text):
    import hashlib
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def payload(event="PreCompact", sid=SID, transcript=None, **extra):
    p = {"session_id": sid, "transcript_path": transcript or f"<home:json>/.claude/projects/proj1/{sid}.jsonl",
         "cwd": "<home:json>", "hook_event_name": event}
    p.update(extra)
    if sid is None:
        del p["session_id"]
    if event is None:
        del p["hook_event_name"]
    return he.js(p)


# ---- the state dump -----------------------------------------------------------------------

def mask_cache(value, now):
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return "<epoch>" if abs(value - now) < EPOCH_WINDOW else value
    if isinstance(value, str):
        return ISO_RE.sub("<iso>", value)
    if isinstance(value, list):
        return [mask_cache(v, now) for v in value]
    if isinstance(value, dict):
        out = {}
        for k, v in value.items():
            if k in ("progressive_capture_ms", "inode", "device"):
                # the transcript tracker's file id: NTFS hands every new file another one
                out[k] = 0
            elif k == "anchor" and isinstance(v, str):
                # sha256 of the transcript's last 4 KiB: a boundary row there holds a clock time
                out[k] = "<sha>"
            elif isinstance(v, str) and "checkpoints" in v and v.endswith(".md"):
                out[k] = "<ck>/" + CK_TS.sub("<ts>-u<id>", re.split(r"[\\/]", v)[-1])
            else:
                out[k] = mask_cache(v, now)
        return out
    return value


def cache_text(path):
    """A quality cache as parsed JSON with the clocks masked (key order kept)."""
    return json.dumps(mask_cache(json.loads(path.read_bytes().decode("utf-8")), time.time()), indent=2)


def compact_state(home):
    state = he.dump_state(home)
    fixed = []
    for name, value in state["files"]:
        if CACHE_RE.match(name):
            value = cache_text(home / name)
        fixed.append((name, value))
    state["files"] = fixed
    return state


def prep(base):
    return he.shared_work(base)


# ---- capture and failure ---------------------------------------------------------------------

def capture_scenarios(event, label):
    out = []

    def one(name, stdin, expected, setup=None, env=None):
        out.append((name, stdin if isinstance(stdin, list) else [stdin], setup, expected, env))

    native, fast = NATIVE, "fast"
    one(f"{label}: transcript and quality cache", payload(event), native, seed())
    one(f"{label}: a richer transcript", payload(event), native, seed(lines=RICH))
    one(f"{label}: extra payload fields", payload(event, trigger="auto", custom_instructions="keep it short",
                                                  agent_id="agent-1"), native, seed())
    one(f"{label}: no event name", payload(None), native, seed())
    one(f"{label}: cold quality cache scores the transcript", payload(event), native, seed(cache=None))
    # the transcript path is the session's own file, so only the id is missing (its stem names the checkpoint)
    one(f"{label}: no session id", payload(event, sid=None, transcript=f"<home:json>/.claude/projects/proj1/{SID}.jsonl"),
        native, seed())
    one(f"{label}: a fresh compact boundary in the transcript", payload(event), native, seed(boundary_ago=20))
    one(f"{label}: twice in a row", [payload(event), payload(event)], native, seed())
    one(f"{label}: transcript outside the projects dir", payload(event, transcript=str(he.SHARED["transcript"])),
        native, seed())
    # hand-offs: _current_jsonl_for_hook, Path.resolve of a missing file, non-str identity
    one(f"{label}: transcript file missing", payload(event), fast, seed(lines=None))
    one(f"{label}: no transcript path", he.js({"hook_event_name": event, "session_id": SID}), fast, seed())
    one(f"{label}: empty payload", b"{}", fast, seed())
    one(f"{label}: payload is a list", b"[1]", fast, seed())
    one(f"{label}: session id that is a number", payload(event, sid=5), fast, seed())
    return out


def capture_suite():
    return hg.Suite("capture", MEASURE, ["compact-capture", "--trigger", "auto", "--quiet"], FIXTURES / "capture",
                    lambda: capture_scenarios("PreCompact", "capture"), NATIVE, prep=prep, state=compact_state,
                    warm=(payload(), seed()), env=SUITE_ENV)


def failure_suite():
    return hg.Suite("failure", MEASURE, ["compact-capture", "--trigger", "stop-failure", "--quiet"], FIXTURES / "failure",
                    lambda: capture_scenarios("StopFailure", "failure"), NATIVE, prep=prep, state=compact_state,
                    warm=(payload("StopFailure"), seed()), env=SUITE_ENV)


# ---- dynamic ---------------------------------------------------------------------------------------

def dynamic_scenarios():
    out = []

    def one(name, stdin, expected, setup=None, env=None):
        out.append((name, stdin if isinstance(stdin, list) else [stdin], setup, expected, env))

    native, fast = NATIVE, "fast"
    edited, big = str(he.SHARED["edited"]), str(he.SHARED["big"])
    transcript, compacted = str(he.SHARED["transcript"]), str(he.SHARED["compacted"])
    dyn = payload("PreCompact")
    rich = store(
        files=[(edited, 3, 400, 9.0), (big, 3, 300, 8.0), (transcript, 2, 250, 7.0), (compacted, 1, 900, 1.0)],
        outputs=[("t1", "Bash", "go test ./...", 1200), ("t2", "Read", "x" * 80, 800)],
        intel=[("t1", "Bash", "tests ran\nERR: boom in big.py", 2.0), ("t3", "Bash", "plain finding", 1.0)],
        meta={"current_mode": "debug", "quality_score": "41.6",
              "session_decisions": json.dumps(["use sqlite", "keep the hook quiet"]),
              "checkpoint_edit:" + sha(edited): "1"})
    sidecar = {"session_id": SID, "active_task": "port the hooks", "modified_files": [{"path": edited}],
               "open_questions": ["does big.py stay?"], "decisions": ["ship natively"],
               "task_state": {"objective": {"text": "port the hooks"},
                              "requirements": [{"text": "finish the compacted.jsonl cleanup", "status": "Completed"},
                                               {"text": "keep big.py stable", "status": "open"}],
                              "dead_ends": [{"target": "transcript.jsonl", "text": "tried it"}],
                              "next_action": {"text": "run the tests"}}}
    ck = checkpoint(SID, "# Checkpoint\n\n## Active\nported the dynamic compaction hint natively\n", sidecar)
    # the guidance
    one("dynamic: no session store", dyn, native)
    one("dynamic: empty session store", dyn, native, store())
    one("dynamic: no session id", he.js({"hook_event_name": "PreCompact"}), native)
    one("dynamic: session id that is a number", payload(sid=5), native)
    one("dynamic: session id that is a list", he.js({"session_id": ["a"]}), native)
    one("dynamic: files, outputs, findings, decisions, closed work", dyn, native, combine(rich, ck))
    one("dynamic: the same without a checkpoint", dyn, native, rich)
    one("dynamic: legacy sidecar", dyn, native,
        combine(rich, checkpoint(SID, "# Checkpoint\n\n## Active\nlegacy sidecar body\n",
                                 {"active_task": "port the hooks", "continuation": "keep big.py stable"})))
    one("dynamic: mode code, decisions only", dyn, native,
        store(files=[(edited, 2, 10, 5.0)], meta={"current_mode": "code", "session_decisions": json.dumps(["a", "b", "c"])}))
    one("dynamic: unknown mode", dyn, native,
        store(files=[(edited, 2, 10, 5.0)], meta={"current_mode": "weird"}))
    one("dynamic: an anchor from an earlier compaction is merged", dyn, native,
        combine(rich, store(sid=SID, meta={"compact_anchor": json.dumps(
            {"errors": ["ERR: old"], "decisions": ["use sqlite", "older decision"], "extra": [1, 2.5, None]})})))
    one("dynamic: anchor that is not JSON", dyn, native, store(files=[(edited, 2, 10, 5.0)], meta={"compact_anchor": "{nope"}))
    one("dynamic: anchor that is a list", dyn, native, store(files=[(edited, 2, 10, 5.0)], meta={"compact_anchor": "[1]"}))
    one("dynamic: session decisions that are not JSON", dyn, native,
        store(files=[(edited, 2, 10, 5.0)], meta={"session_decisions": "not json"}))
    one("dynamic: quality warning only", dyn, native,
        store(files=[(edited, 2, 10, 5.0)], meta={"quality_score": "12"}))
    one("dynamic: quality score that is not a number", dyn, native,
        store(files=[(edited, 2, 10, 5.0)], meta={"quality_score": "high"}))
    one("dynamic: output cut at the cap", dyn, native,
        store(files=[(f"{edited}.{'d' * 300}.{i}", 5, 10, float(i)) for i in range(8)]))
    one("dynamic: twice in a row", [dyn, dyn], native, combine(rich, ck))
    # hand-offs
    one("dynamic: odd session id", payload(sid="bad id/x"), fast)
    one("dynamic: payload is a list", b"[1]", fast)
    return out


def dynamic_suite():
    return hg.Suite("dynamic", MEASURE, ["dynamic-compact-instructions", "--quiet"], FIXTURES / "dynamic",
                    dynamic_scenarios, NATIVE, prep=prep, state=compact_state,
                    warm=(payload(), store()), env=SUITE_ENV)


# ---- clear -------------------------------------------------------------------------------------------

def legacy_cache(sid=SID):
    """The legacy per-session read cache and the decisions log handle_clear removes, and another
    session's cache it must leave."""
    def setup(home):
        d = home / "snap" / "read-cache"
        (d / "decisions").mkdir(parents=True, exist_ok=True)
        (d / f"{sid}.json").write_text("{}", encoding="utf-8")
        (d / "decisions" / f"{sid}.jsonl").write_text('{"d": 1}\n', encoding="utf-8")
        (d / "other.json").write_text("{}", encoding="utf-8")
    return setup


def clear_scenarios():
    out = []

    def one(name, stdin, expected, setup=None, env=None):
        out.append((name, stdin if isinstance(stdin, list) else [stdin], setup, expected, env))

    native, fast = NATIVE, "fast"
    clr = he.js({"session_id": SID, "hook_event_name": "PreCompact"})
    filled = store(files=[("a.go", 2, 10, 5.0), ("b.go", 1, 20, 6.0)], cached=[("a.go", "package a")], meta={"reset_epoch": "4"})
    one("clear: a session with reads, cached content and an epoch", clr, native, combine(filled, legacy_cache()))
    one("clear: the epoch starts at 1", clr, native, store(files=[("a.go", 2, 10, 5.0)]))
    one("clear: no store yet", clr, native)
    one("clear: twice in a row", [clr, clr], native, combine(filled, legacy_cache()))
    one("clear: a cwd change", he.js({"session_id": SID, "hook_event_name": "CwdChanged", "cwd": "<home:json>"}),
        native, combine(filled, legacy_cache()))
    one("clear: agent id wins over the session id", he.js({"session_id": SID, "agent_id": "agent-7"}), native,
        combine(store(sid="agent-7", files=[("x.go", 2, 10, 5.0)]), store(files=[("a.go", 2, 10, 5.0)])))
    one("clear: session id with surrounding whitespace", he.js({"session_id": f" {SID}\n"}), native, filled)
    one("clear: decisions directory missing", clr, native, filled)
    # hand-offs: handle_clear("all") and ids the store sanitizes
    one("clear: no session id means all", b"{}", fast, legacy_cache())
    one("clear: session id all", he.js({"session_id": "all"}), fast, legacy_cache())
    one("clear: odd session id", he.js({"session_id": "bad id/x"}), fast)
    one("clear: session id that is a list", he.js({"session_id": ["a"]}), fast)
    one("clear: payload is a list", b"[1]", fast)
    return out


def clear_suite():
    return hg.Suite("clear", READ_CACHE, ["--clear", "--quiet"], FIXTURES / "clear", clear_scenarios, NATIVE,
                    prep=prep, state=compact_state, warm=(he.js({"session_id": SID}), store()), env=SUITE_ENV)


# ---- post ------------------------------------------------------------------------------------------------

def post_scenarios():
    out = []

    def one(name, stdin, expected, setup=None, env=None):
        out.append((name, stdin if isinstance(stdin, list) else [stdin], setup, expected, env))

    native, fast = NATIVE, "fast"
    post = payload("PostCompact")
    # A nudge that fired long ago: outside the follow-through window, so no credit and no trends.db, and
    # the fire state is consumed. (A credit inside the window, and a bump pending inside the 60 s window,
    # need clock-relative cache values, which a recording cannot hold: TestPcPost* in Go cover them.)
    old_fire = {"_nudge_fill_pct_at_fire": 90, "_nudge_fire_epoch": 1000000000.0, "_nudge_count": 1}
    one("post: a refresh counts the compaction", post, native, seed())
    one("post: a richer transcript", post, native, seed(lines=RICH))
    one("post: twice in a row counts once", [post, post], native, seed())
    one("post: a boundary already in the transcript", post, native, seed(boundary_ago=20))
    one("post: a stale boundary is not the compaction", post, native, seed(boundary_ago=900))
    one("post: cold cache bootstraps", post, native, seed(cache=None))
    one("post: earlier compactions are counted on", post, native, seed(extra={"compactions": 2}))
    one("post: an old bump does not hold the count", post, native,
        seed(extra={"compactions": 1, "_compact_bumped_at": 1000000000.0}))
    one("post: nudge state outside the window is consumed", post, native, seed(extra=old_fire))
    one("post: no event name", payload(None), native, seed())
    one("post: extra payload fields", payload("PostCompact", trigger="auto", compact_summary="short"), native, seed())
    # hand-offs
    one("post: SessionStart event", payload("SessionStart"), fast, seed())
    one("post: no transcript path", he.js({"hook_event_name": "PostCompact", "session_id": SID}), fast, seed())
    one("post: transcript file missing", post, fast, seed(lines=None))
    one("post: transcript path that is a number", he.js({"hook_event_name": "PostCompact", "transcript_path": 5}), fast, seed())
    one("post: payload is a list", b"[1]", fast, seed())
    return out


def post_suite():
    return hg.Suite("post", MEASURE, ["quality-cache", "--force", "--quiet"], FIXTURES / "post", post_scenarios,
                    NATIVE, prep=prep, state=compact_state, warm=(payload("PostCompact"), seed()), env=SUITE_ENV)


# ---- driver ----------------------------------------------------------------------------------------------

def suites():
    return [capture_suite(), failure_suite(), dynamic_suite(), clear_suite(), post_suite()]


def main():
    sys.stdout.reconfigure(line_buffering=True)
    args = sys.argv[1:]
    code = 0
    if len(args) >= 2 and args[0] == "--record":
        out = Path(args[1]).resolve()
        for s in suites():
            code |= hg.record_fixtures(s, out / s.label)
        return code
    if len(args) >= 2 and args[0] == "--check":
        committed = Path(args[1]).resolve()
        fresh = Path(args[2]).resolve() if len(args) > 2 else None
        for s in suites():
            code |= hg.check_fixtures(s, committed / s.label, fresh / s.label if fresh else None)
        return code
    toidx = Path(args[0]).resolve()
    failures = sum(hg.compare(s, toidx) for s in suites())
    print("OK" if not failures else f"FAILED ({failures})")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
