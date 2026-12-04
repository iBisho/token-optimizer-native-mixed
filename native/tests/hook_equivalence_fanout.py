"""Check the native pre-fanout checkpoint against hooks/run.py (Windows; run by CI).

`toidx hook run.py skills/token-optimizer/scripts/measure.py checkpoint-trigger --milestone
pre-fanout --quiet` (hooks.json: PreToolUse on Agent|Task, async) answers a payload itself
when it is certain of continuity.checkpoint_trigger()'s outcome (native/toidx/pf_run.go): the
milestone checkpoint of the session's transcript and the quality cache it updates
(milestones_captured, milestone_history, last_checkpoint_*), or nothing at all (no transcript,
a cooldown, a milestone taken before). This script runs each scenario twice, through
`python hooks/run.py ...` and through `toidx hook ...`, in fresh homes, and compares the exit
codes, stdout and a dump of the home, plus the path toidx took ("fanout-native", or "fast"
when it handed the call to Python).

    python native/tests/hook_equivalence_fanout.py path/to/toidx.exe
    python native/tests/hook_equivalence_fanout.py --record native/toidx/testdata/fanout
    python native/tests/hook_equivalence_fanout.py --check native/toidx/testdata/fanout

The driver (record / check / compare) and the helpers come from hook_equivalence_guard.py and
hook_equivalence.py. The state dump keeps each quality cache as parsed JSON (key order kept)
with the clocks of the hook's own writes masked: last_checkpoint_epoch, the timestamp of its
milestone_history entry and the checkpoint's file name in last_checkpoint_path.
"""
import json
import os
import re
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_equivalence as he  # noqa: E402
import hook_equivalence_guard as hg  # noqa: E402

MEASURE = "skills/token-optimizer/scripts/measure.py"
ARGS = ["checkpoint-trigger", "--milestone", "pre-fanout", "--quiet"]
SID = "eq-fanout-1"
CACHE_RE = re.compile(r"^\.claude/token-optimizer/quality-cache-.*\.json$")
CK_TS = re.compile(r"\d{8}-\d{6}-u[0-9a-f]{16}")
FAR_FUTURE = 4102444800  # 2100-01-01: a cooldown that never ends, whatever the clock says

LINES = [
    {"type": "user", "uuid": "u1", "message": {"content": "Fan out the review. You must keep output identical."}},
    {"type": "assistant", "uuid": "a1", "message": {"content": [
        {"type": "text", "text": "I decided to split it because speed matters."},
        {"type": "tool_use", "id": "t1", "name": "Edit", "input": {"file_path": "C:/x/a.go"}}]}},
    {"type": "user", "uuid": "u2", "message": {"content": "Now run the agents please"}},
]
RICH = LINES + [
    {"type": "assistant", "uuid": "a2", "message": {"content": [
        {"type": "tool_use", "id": "t2", "name": "TodoWrite", "input": {"todos": [
            {"content": "Write the harness", "status": "in_progress", "activeForm": "Writing the harness"},
            {"content": "Run it in CI", "status": "pending", "activeForm": "Running it in CI"}]}},
        {"type": "tool_use", "id": "t3", "name": "Task", "input": {"description": "review", "prompt": "Review it"}}]}},
    {"type": "user", "uuid": "u3", "message": {"content": [
        {"type": "tool_result", "tool_use_id": "t3", "is_error": True, "content": "Error: agent failed"}]}},
    {"type": "assistant", "uuid": "a3", "message": {"content": [
        {"type": "text", "text": "I will retry. The next step is to rerun the review."}]}},
]
CACHE = {"score": 60.5, "grade": "C", "measured": True, "model": "opus", "topic": "ports", "fill_pct": 45.0,
         "model_context_window": 1000000, "signals": {"a": 90.0, "b": 12},
         "breakdown": {"context_fill_degradation": {"fill_pct": 45.0, "model_context_window": 1000000}}}


def seed(sid=SID, lines=LINES, cache=CACHE, extra=None, second=None):
    """Transcript(s) under <claude home>/projects and the session's quality cache.
    `second` = (sid, lines): another transcript with the same mtime."""
    def setup(home):
        proj = home / ".claude" / "projects" / "proj1"
        proj.mkdir(parents=True, exist_ok=True)
        files = []
        if lines is not None:
            files.append((proj / f"{sid}.jsonl", lines))
        if second is not None:
            files.append((proj / f"{second[0]}.jsonl", second[1]))
        for path, content in files:
            path.write_bytes(("\n".join(json.dumps(l) for l in content) + "\n").encode("utf-8"))
        if second is not None:
            stamp = os.stat(files[0][0]).st_mtime_ns
            for path, _ in files:
                os.utime(path, ns=(stamp, stamp))
        if cache is not None:
            d = home / ".claude" / "token-optimizer"
            d.mkdir(parents=True, exist_ok=True)
            raw = cache if isinstance(cache, bytes) else json.dumps(dict(cache, **(extra or {}))).encode("utf-8")
            (d / f"quality-cache-{sid}.json").write_bytes(raw)
    return setup


def payload(sid=SID, **extra):
    p = {"session_id": sid, "transcript_path": f"<home:json>/.claude/projects/proj1/{sid}.jsonl",
         "cwd": "<home:json>", "hook_event_name": "PreToolUse", "tool_name": "Agent",
         "tool_input": {"description": "review", "prompt": "Review the diff"}, "tool_use_id": "toolu_fan"}
    p.update(extra)
    if sid is None:
        del p["session_id"]
    return he.js(p)


def scenarios():
    """(name, [stdin bytes, ...], setup(home) or None, path toidx must take, extra env or None)"""
    out = []

    def one(name, stdin, expected, setup=None, env=None):
        out.append((name, stdin if isinstance(stdin, list) else [stdin], setup, expected, env))

    native, fast = "fanout-native", "fast"
    # Seeded timestamps older than the recorder's 400-day window (hook_equivalence_guard.REL_WINDOW): inside
    # it they become <isonow-N> with N = seconds since the seed, which differs between two recordings.
    history = [{"trigger": "milestone-edit-batch", "write_count": n, "unique_file_count": 1,
                "timestamp": f"2020-01-01T00:00:0{n % 10}+00:00"} for n in range(1, 11)]
    # a capture
    one("capture: transcript and quality cache", payload(), native, seed())
    one("capture: a richer transcript", payload(), native, seed(lines=RICH))
    one("capture: cold quality cache scores the transcript", payload(), native, seed(cache=None))
    one("capture: no session id, the newest transcript", payload(sid=None), native, seed())
    one("capture: unknown session id, the newest transcript", payload(sid="eq-nobody-9"), native, seed())
    one("capture: session id of an empty payload, newest transcript", b"{}", native, seed())
    one("capture: the cache's reduced model window", payload(), native,
        seed(extra={"compact_window_reduced": True, "model_fill_pct": 12.3}))
    one("capture: earlier milestones and a full history", payload(), native,
        seed(extra={"milestones_captured": ["edit-batch", "a-first"], "milestone_history": history}))
    one("capture: cooldown from another time is over", payload(), native,
        seed(extra={"last_checkpoint_epoch": 1000000000, "last_checkpoint_trigger": "quality-70"}))
    one("capture: twice in a row, the second changes nothing", [payload(), payload()], native, seed())
    # nothing to do
    one("no-op: no transcript at all", payload(), native, seed(lines=None, cache=None))
    one("no-op: milestone already captured", payload(), native,
        seed(extra={"milestones_captured": ["pre-fanout"]}))
    one("no-op: cooldown running", payload(), native, seed(extra={"last_checkpoint_epoch": FAR_FUTURE}))
    # hand-offs
    one("hand-off: payload is a list", b"[1]", fast, seed())
    one("hand-off: session id that is a number", payload(sid=5), fast, seed())
    one("hand-off: two newest transcripts with one mtime", payload(sid="eq-nobody-9"), fast,
        seed(second=("eq-fanout-2", LINES)))
    one("hand-off: milestones that are not text", payload(), fast, seed(extra={"milestones_captured": [1]}))
    one("hand-off: a cache that is a list", payload(), fast, seed(cache=b"[1]"))
    return out


def cache_text(path):
    """A quality cache as parsed JSON with the hook's own clocks masked (key order kept)."""
    import time
    data = json.loads(path.read_bytes().decode("utf-8"))
    if isinstance(data, dict):
        ep = data.get("last_checkpoint_epoch")
        if isinstance(ep, (int, float)) and not isinstance(ep, bool) and abs(ep - time.time()) < 86400:
            data["last_checkpoint_epoch"] = "<epoch>"
        for item in data.get("milestone_history") or []:
            if isinstance(item, dict) and item.get("trigger") == "milestone-pre-fanout":
                item["timestamp"] = "<iso>"
        cp = data.get("last_checkpoint_path")
        if isinstance(cp, str) and "checkpoints" in cp and cp.endswith(".md"):
            data["last_checkpoint_path"] = "<ck>/" + CK_TS.sub("<ts>-u<id>", re.split(r"[\\/]", cp)[-1])
    return json.dumps(data, indent=2)


def fanout_state(home):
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


def main_fanout():
    # measure.py compiles cold on the first run: warm it once, and keep run.py's 2 s entry budget from
    # cutting a slow CI runner short (TOKEN_OPTIMIZER_HOOK_BUDGET_MS is honoured by both sides).
    suite = hg.Suite("fanout", MEASURE, ARGS, he.REPO / "native" / "toidx" / "testdata" / "fanout", scenarios,
                     "fanout-native", prep=prep, state=fanout_state, warm=(payload(), seed()),
                     env={"TOKEN_OPTIMIZER_COLD_COMPILE_WAIT_S": "-1", "TOKEN_OPTIMIZER_HOOK_BUDGET_MS": "120000"})
    return hg.main(suite)


if __name__ == "__main__":
    sys.exit(main_fanout())
