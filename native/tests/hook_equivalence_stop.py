"""Check the native Stop / SessionEnd hook against hooks/run.py (Windows; run by CI).

`toidx hook run.py hooks/stop_runner.py` answers a Stop or SessionEnd payload itself when
it is certain of stop_runner.main()'s outcome (native/toidx/st_run.go): the hook-status
note, the Stop checkpoint (compact_capture, trigger "stop"), the SessionEnd marker and the
start of the detached flush worker. This script runs each scenario twice, through
`python hooks/run.py ...` and through `toidx hook ...`, in fresh homes, and compares the
exit codes, stdout and a dump of the home, plus the path toidx took ("stop-native", or
"fast" when it handed the call to Python).

    python native/tests/hook_equivalence_stop.py path/to/toidx.exe
    python native/tests/hook_equivalence_stop.py --record native/toidx/testdata/stop
    python native/tests/hook_equivalence_stop.py --check native/toidx/testdata/stop

The detached flush worker both paths start is made harmless and deterministic: every
scenario seeds a fresh snapshot/.session-end-flush.lock directory, so the worker only
records "stop_flush: skipped" in hook-status.json and exits; the script waits for that
note before it reads the home. The state dump keeps only the hook's own key of
hook-status.json ("stop_payload"), and masks the clocks of the keep-warm markers
(kw2-ended-*), which hold repr(time.time()).

The driver (record / check / compare) and the helpers come from hook_equivalence_guard.py
and hook_equivalence.py.
"""
import json
import re
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_equivalence as he  # noqa: E402
import hook_equivalence_guard as hg  # noqa: E402

STOP = "hooks/stop_runner.py"
SID = "eq-stop-1"
STATUS_REL = Path(".claude") / "token-optimizer" / "hook-status.json"

LINES = [
    {"type": "user", "uuid": "u1", "message": {"content": "Port the stop hook. You must keep output identical."}},
    {"type": "assistant", "uuid": "a1", "message": {"content": [
        {"type": "text", "text": "I decided to port it because speed matters."},
        {"type": "tool_use", "id": "t1", "name": "Edit", "input": {"file_path": "C:/x/a.go"}}]}},
    {"type": "user", "uuid": "u2", "message": {"content": "Now run the tests please"}},
]
CACHE = {"score": 60.5, "grade": "C", "measured": True, "model": "opus", "topic": "ports", "fill_pct": 45.0,
         "model_context_window": 1000000, "signals": {"a": 90.0, "b": 12},
         "breakdown": {"context_fill_degradation": {"fill_pct": 45.0, "model_context_window": 1000000}}}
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


USAGE = [
    {"type": "user", "uuid": "u1", "timestamp": "2026-11-30T10:00:00.000Z",
     "message": {"content": "Port the stop hook. You must keep output identical."}},
    {"type": "assistant", "uuid": "a1", "timestamp": "2026-11-30T10:00:05.000Z", "message": {
        "model": "claude-opus-5-5",
        "content": [{"type": "text", "text": "I decided to port it because speed matters."},
                    {"type": "tool_use", "id": "t1", "name": "Edit", "input": {"file_path": "C:/x/a.go"}}],
        "usage": {"input_tokens": 150000, "cache_read_input_tokens": 60000, "cache_creation_input_tokens": 0,
                  "output_tokens": 200}}},
    {"type": "user", "uuid": "u2", "timestamp": "2026-11-30T10:00:30.000Z",
     "message": {"content": "Now run the tests please"}},
]


def seed(sid=SID, lines=LINES, cache=CACHE, status=None):
    """Transcript under <claude home>/projects, its quality cache, an optional
    hook-status.json, and the fresh flush lock that keeps the spawned worker idle."""
    def setup(home):
        (home / "snap" / ".session-end-flush.lock").mkdir(parents=True, exist_ok=True)
        if lines is not None:
            proj = home / ".claude" / "projects" / "proj1"
            proj.mkdir(parents=True, exist_ok=True)
            (proj / f"{sid}.jsonl").write_bytes(("\n".join(json.dumps(l) for l in lines) + "\n").encode("utf-8"))
        if cache is not None:
            d = home / ".claude" / "token-optimizer"
            d.mkdir(parents=True, exist_ok=True)
            (d / f"quality-cache-{sid}.json").write_bytes(json.dumps(cache).encode("utf-8"))
        if status is not None:
            p = home / STATUS_REL
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_bytes(status)
    return setup


def payload(event="Stop", sid=SID, transcript=None, **extra):
    p = {"session_id": sid, "transcript_path": transcript or f"<home:json>/.claude/projects/proj1/{sid}.jsonl",
         "cwd": "<home:json>", "hook_event_name": event}
    p.update(extra)
    if event is None:
        del p["hook_event_name"]
    return he.js(p)


def end_payload(sid=SID, **extra):
    p = {"session_id": sid, "transcript_path": f"<home:json>/.claude/projects/proj1/{sid}.jsonl",
         "cwd": "<home:json>", "hook_event_name": "SessionEnd", "reason": "other"}
    p.update(extra)
    return he.js(p)


def stop_scenarios():
    """(name, [stdin bytes, ...], setup(home) or None, path toidx must take, extra env or None)"""
    out = []

    def one(name, stdin, expected, setup=None, env=None):
        out.append((name, stdin if isinstance(stdin, list) else [stdin], setup, expected, env))

    native, fast = "stop-native", "fast"
    # Stop
    one("stop: transcript and quality cache", payload(), native, seed())
    one("stop: a richer transcript", payload(), native, seed(lines=RICH))
    one("stop: no event name counts as Stop", payload(event=None), native, seed())
    one("stop: extra payload fields", payload(stop_hook_active=True, permission_mode="default", agent_id="agent-1"),
        native, seed())
    # Path.resolve() accepts a missing file: the placeholder checkpoint ("No transcript data available")
    one("stop: transcript file missing (placeholder checkpoint)", payload(), native, seed(lines=None, cache=None))
    one("stop: transcript in a project directory that does not exist",
        payload(transcript="<home:json>/.claude/projects/nowhere/eq-stop-1.jsonl"), native, seed(lines=None, cache=None))
    one("stop: transcript outside the projects dir", payload(transcript=str(he.SHARED["transcript"])), native, seed())
    # A cold cache is scored from the transcript (continuity.compact_capture -> _parse_jsonl_for_quality)
    one("stop: cold quality cache", payload(), native, seed(cache=None))
    one("stop: cold quality cache, richer transcript", payload(), native, seed(lines=RICH, cache=None))
    one("stop: cold quality cache, transcript with usage", payload(), native, seed(lines=USAGE, cache=None))
    one("stop: cache without a score counts as cold", payload(), native, seed(cache={"grade": "C", "measured": True}))
    one("stop: no identity", he.js({"hook_event_name": "Stop"}), fast, seed())
    one("stop: no transcript path", he.js({"hook_event_name": "Stop", "session_id": SID}), fast, seed())
    one("stop: payload is a list", b"[1]", fast, seed())
    one("stop: empty payload", b"{}", fast, seed())
    one("stop: hook-status.json with other keys",
        payload(), native, seed(status=b'{\r\n  "stop_flush": {\r\n    "at": "2020-01-01T00:00:00+00:00",\r\n'
                                       b'    "result": "ran"\r\n  },\r\n  "stop_payload": 5\r\n}'))
    one("stop: unreadable hook-status.json", payload(), native, seed(status=b"{not json"))
    one("stop: hook-status.json that is a list", payload(), native, seed(status=b"[1, 2]"))
    # SessionEnd
    one("session end: with a session id", end_payload(), native, seed())
    one("session end: event name in lower case", he.js({"session_id": SID, "hook_event_name": "sessionend"}), native, seed())
    one("session end: no session id", he.js({"hook_event_name": "SessionEnd", "reason": "clear"}), native, seed())
    one("session end: odd session id", end_payload(sid="odd id/with:chars"), native, seed())
    one("session end: unicode session id", end_payload(sid="sess-é"), native, seed())
    return out


def prep(base):
    work = he.shared_work(base)
    return work


def wait_worker(home, timeout=40.0):
    """The flush worker both paths start records stop_flush in hook-status.json."""
    p = home / STATUS_REL
    end = time.time() + timeout
    while time.time() < end:
        try:
            if "stop_flush" in json.loads(p.read_text(encoding="utf-8")):
                return True
        except (OSError, ValueError):
            pass
        time.sleep(0.1)
    return False


ENDED = re.compile(r"^snap/kw2-ended-<id><id>$")
ENDS = re.compile(r"^snap/kw2-ends/kw2-ended-<id><id>\.[0-9a-f]{16}$")


def status_text(path):
    """hook-status.json reduced to the part the hook writes, the clock masked."""
    data = json.loads(path.read_bytes().decode("utf-8").replace("\r\n", "\n"))
    keep = {}
    if isinstance(data, dict) and isinstance(data.get("stop_payload"), dict):
        keep["stop_payload"] = {"at": "<iso>", "result": data["stop_payload"].get("result")}
    return json.dumps(keep, indent=2)


def stop_state(home):
    state = he.dump_state(home)
    fixed = []
    for name, value in state["files"]:
        if ENDED.match(name):
            value = "<ts>"  # repr(time.time())
        elif ENDS.match(name):
            name, value = re.sub(r"\.[0-9a-f]{16}$", ".<id>", name), "<ts>"
        elif name == STATUS_REL.as_posix():
            value = status_text(home / name)
        fixed.append((name, value))
    state["files"] = fixed
    return state


def main_stop():
    # stop_runner imports measure.py; a cold bytecode cache would make module_runner give up after 7 s
    # (TOKEN_OPTIMIZER_COLD_COMPILE_WAIT_S < 0 compiles inline instead), so one warm-up run goes first.
    suite = hg.Suite("stop", STOP, [], he.REPO / "native" / "toidx" / "testdata" / "stop", stop_scenarios, "stop-native",
                     prep=prep, state=stop_state, settle=wait_worker, warm=(payload(), seed()),
                     env={"TOKEN_OPTIMIZER_COLD_COMPILE_WAIT_S": "-1"})
    return hg.main(suite)


if __name__ == "__main__":
    sys.exit(main_stop())
