"""Check `toidx hook` against hooks/run.py (Windows; run by CI).

Builds a throwaway plugin root (the real hooks/, skills/ scripts and
manifests, plus a probe runner that records its argv and environment), then
runs each scenario twice, through `python hooks/run.py` and through
`toidx hook`, and compares what the probe saw (or that it did not run).

    python native/tests/hook_equivalence.py path/to/toidx.exe
    python native/tests/hook_equivalence.py --record native/toidx/testdata/posttool

    python native/tests/hook_equivalence.py --check native/toidx/testdata/posttool

--record writes the golden fixtures TestPostToolGolden replays (run.py side only);
--check re-records into a temp dir and fails when the committed ones are stale.
"""
import base64
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
PROBE = '''import json, os, sys
out = os.environ["PROBE_OUT"]
keys = ("PYTHONUTF8", "PYTHONIOENCODING", "TOKEN_OPTIMIZER_RUNTIME", "CLAUDE_PLUGIN_ROOT",
        "PYTHONPYCACHEPREFIX", "TOKEN_OPTIMIZER_HOOK_PARENT_PID", "TOKEN_OPTIMIZER_HOOK_PARENT_START")
with open(out, "w", encoding="utf-8") as f:
    json.dump({"argv": sys.argv[1:], "stdin": sys.stdin.read(),
               "env": {k: os.environ.get(k) for k in keys}}, f)
print("probe stdout")
'''
# Stands in for hooks/posttooluse_runner.py: records the exact stdin bytes.
POST_PROBE = '''import hashlib, json, os, sys
data = sys.stdin.buffer.read()
with open(os.environ["PROBE_OUT"], "w", encoding="utf-8") as f:
    json.dump({"argv": sys.argv[1:], "len": len(data), "sha256": hashlib.sha256(data).hexdigest()}, f)
print("probe stdout")
'''
POSTTOOL = "hooks/posttooluse_runner.py"


def build_root(base):
    root = base / "plugin"
    shutil.copytree(REPO / "hooks", root / "hooks")
    shutil.copytree(REPO / ".claude-plugin", root / ".claude-plugin")
    shutil.copytree(REPO / "skills" / "token-optimizer" / "scripts", root / "skills" / "token-optimizer" / "scripts",
                    ignore=shutil.ignore_patterns("__pycache__"))
    (root / "hooks" / "probe_runner.py").write_text(PROBE, encoding="utf-8")
    return root


def record(home, env):
    key = hashlib.sha256(("v1\0" + env.get("PATH", "") + "\0" + env.get("TOKEN_OPTIMIZER_PYTHON", "")).encode()).hexdigest()[:24]
    path = home / ".cache" / "token-optimizer" / "native-hook" / f"python-{key}.txt"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(("v1\n" + sys.executable + "\n").encode())


# The runner's budget notices on stderr (Python and toidx print the same):
# HookDeadline's "hook budget exceeded; skipping" (the 2.5 s runner budget ran
# out and the process exited mid-run, e.g. leaving a hot -journal) and
# _report_budget_exhausted's "<handler> budget exceeded N s; continuing" /
# "... budget was exhausted before dispatch; skipping" (a handler overran or
# was skipped, and a hook_budget/budget_exhausted row shifts later
# AUTOINCREMENT ids). Either depends on the machine's speed at that moment,
# so such a run says nothing about equivalence.
BUDGET_NOTICE = re.compile(rb"\[Token Optimizer\] [^\n]*budget (?:exceeded|was exhausted)")


def timing_cut(stderr):
    return BUDGET_NOTICE.search(stderr) is not None


def budget_notices(stderr):
    """The budget notice lines on stderr, as text."""
    return [line.decode("utf-8", "replace").strip() for line in stderr.splitlines()
            if BUDGET_NOTICE.search(line)]


def run(cmd, env, out, stdin=b"payload", errs=None):
    if out.exists():
        out.unlink()
    proc = subprocess.run(cmd, input=stdin, capture_output=True, env=env, timeout=120)
    if errs is not None:
        errs.append(proc.stderr)
    seen = json.loads(out.read_text(encoding="utf-8")) if out.exists() else None
    if seen and seen.get("env", {}).get("TOKEN_OPTIMIZER_HOOK_PARENT_PID"):
        seen["env"]["TOKEN_OPTIMIZER_HOOK_PARENT_PID"] = "<pid>"  # differs by construction
    return proc.returncode, proc.stdout, seen


SHARED = {}  # files both paths of a scenario point at (set by posttool_checks)


def expand_home(stdin, home):
    """A payload names the scenario's home as <home:json> (the JSON-escaped
    path, for use inside a string): each run has its own home, so the path is
    filled in when the payload is sent."""
    return stdin.replace(b"<home:json>", json.dumps(str(home))[1:-1].encode("utf-8"))


def js(obj, ascii_only=True):
    return json.dumps(obj, ensure_ascii=ascii_only).encode("utf-8")


def bash_payload(command, stdout, stderr="", sid="eq-sess", **extra):
    return dict({"hook_event_name": "PostToolUse", "tool_name": "Bash", "session_id": sid,
                 "tool_use_id": "toolu_eq_1", "tool_input": {"command": command},
                 "tool_response": {"stdout": stdout, "stderr": stderr, "interrupted": False, "isImage": False}},
                **extra)


def posttool_payloads():
    """(name, [stdin bytes, ...], setup(home) or None, path toidx must take on
    the last call, extra env). Several payloads run in order in one home (the
    thrash guard needs repeats); the comparison covers every stdout, the exit
    codes and the home's databases and files after the last call."""
    line = "src/module_{:04d}.py:42:    value = compute_something(arg_a, arg_b)\n"
    grep_30k = "".join(line.format(i) for i in range(460))
    grep_300k = "".join(line.format(i) for i in range(4600))

    def fresh_cache(home):
        (home / "snap" / "quality-cache-eq-sess.json").write_text("{}")

    def one(name, payload, path, setup=None, env=None):
        data = payload if isinstance(payload, bytes) else js(payload)
        return (name, [data], setup, path, env)

    def seq(name, payloads, path, setup=None, env=None):
        return (name, [p if isinstance(p, bytes) else js(p) for p in payloads], setup, path, env)

    edited = str(SHARED["edited"])
    missing = str(SHARED["missing"])
    read_small = {"type": "text", "file": {"filePath": edited, "content": "x = 1\n", "numLines": 1,
                                           "startLine": 1, "totalLines": 1}}
    read_large = {"type": "text", "file": {"filePath": edited, "content": "y = 2\n" * 2000, "numLines": 2000,
                                           "startLine": 1, "totalLines": 2000}}
    decision_text = ("We decided to use the pure Go driver because it avoids cgo. "
                     "The key is AKIAIOSFODNN7EXAMPLE and we chose WAL instead of rollback journals. "
                     + "Filler words without any punctuation at all " * 12)
    secret_cmd = "curl -H 'Authorization: Bearer abcdefghijklmnopqrstuvwxyz0123456789' https://example.com/api"
    big_edit = "\n".join(f"/repo/src/file_{i}.py:{i}: TypeError: bad value" if i % 7 == 0 else f"line {i} ok"
                         for i in range(900))
    failure = {"hook_event_name": "PostToolUseFailure", "tool_name": "Bash", "session_id": "eq-sess",
               "tool_input": {"command": "make test"}}
    return [
        one("empty stdin", b"", "posttool"),
        one("unmatched tool", {"tool_name": "WebFetch", "session_id": "eq-sess"}, "posttool"),
        one("unmatched tool, fresh quality cache", {"tool_name": "WebFetch", "session_id": "eq-sess"},
            "posttool", fresh_cache),
        one("failure without exit code", dict(failure, error="Command timed out"), "posttool"),
        one("failure with exit code", dict(failure, error="Exit code 1\nboom"), "posttool-native"),
        seq("failure burn streak", [dict(failure, error=f"Exit code 2\nerror: case {i} failed") for i in range(4)],
            "posttool-native"),
        one("not json", b"not json", "fast"),
        # Bash
        one("bash grep 30k", bash_payload("grep -rn compute_something src", grep_30k), "posttool-native"),
        one("bash grep 300k", bash_payload("grep -rn compute_something src", grep_300k), "posttool-native"),
        one("bash small", bash_payload("ls", "a\nb\n"), "posttool-native"),
        one("bash empty output", bash_payload("true", ""), "posttool-native"),
        one("bash small stderr error", bash_payload("cc main.c", "x", "main.c:1: error: boom"), "posttool-native"),
        one("bash string response", dict(bash_payload("false", ""), tool_response="Error: Exit code 2\nboom"),
            "posttool-native"),
        one("bash interrupted", dict(bash_payload("sleep 9", ""), tool_response={"stdout": "", "interrupted": True}),
            "posttool-native"),
        one("bash secret in command", bash_payload(secret_cmd, "{\"ok\": true}"), "posttool-native"),
        one("bash agent store", bash_payload("pwd", "/repo\n", agent_id="agent-7"), "posttool-native"),
        seq("bash identical streak", [bash_payload("git status", "clean\n")] * 3, "posttool-native"),
        seq("bash identical streak, no updatedToolOutput", [bash_payload("git status", "clean\n")] * 3,
            "posttool-native", env={"TOKEN_OPTIMIZER_NO_UPDATED_TOOL_OUTPUT": "1"}),
        one("bash expand recovery", bash_payload("python measure.py expand abc", "x"), "posttool-native"),
        one("bash holdout", bash_payload("ls", "a\n"), "fast", env={"TOKEN_OPTIMIZER_HOLDOUT": "1"}),
        # PowerShell, Grep, Glob, Read, MCP
        one("powershell small", dict(bash_payload("Get-ChildItem", "a.txt\n"), tool_name="PowerShell"),
            "posttool-native"),
        one("powershell large", dict(bash_payload("Get-Content big.txt", "z" * 6000), tool_name="PowerShell"),
            "posttool-native"),
        one("grep small", {"tool_name": "Grep", "session_id": "eq-sess", "tool_use_id": "toolu_g",
                           "tool_input": {"pattern": "x"},
                           "tool_response": {"mode": "files_with_matches", "filenames": ["a.py"], "numFiles": 1}},
            "posttool-native"),
        one("grep 30k", {"tool_name": "Grep", "session_id": "eq-sess", "tool_use_id": "toolu_g",
                         "tool_input": {"pattern": "compute"},
                         "tool_response": {"mode": "content", "content": grep_30k, "numLines": 460}},
            "posttool-native"),
        one("grep 300k", {"tool_name": "Grep", "session_id": "eq-sess", "tool_use_id": "toolu_g",
                          "tool_input": {"pattern": "compute"},
                          "tool_response": {"mode": "content", "content": grep_300k, "numLines": 4600}},
            "posttool-native"),
        one("glob small", {"tool_name": "Glob", "session_id": "eq-sess", "tool_use_id": "toolu_gl",
                           "tool_input": {"pattern": "*.py"}, "tool_response": {"filenames": ["a.py", "b.py"]}},
            "posttool-native"),
        one("read small", {"tool_name": "Read", "session_id": "eq-sess", "tool_use_id": "toolu_r",
                           "tool_input": {"file_path": edited}, "tool_response": read_small}, "posttool-native"),
        one("read large", {"tool_name": "Read", "session_id": "eq-sess", "tool_use_id": "toolu_r",
                           "tool_input": {"file_path": edited}, "tool_response": read_large}, "posttool-native"),
        one("read with decisions and a credential", {"tool_name": "Read", "session_id": "eq-sess",
                                                     "tool_use_id": "toolu_r", "tool_input": {"file_path": edited},
                                                     "tool_response": decision_text}, "posttool-native"),
        one("mcp small", {"tool_name": "mcp__srv__tool", "session_id": "eq-sess", "tool_use_id": "toolu_m",
                          "tool_input": {"q": 1}, "tool_response": [{"type": "text", "text": "ok"}]},
            "posttool-native"),
        one("mcp image", {"tool_name": "mcp__srv__shot", "session_id": "eq-sess", "tool_use_id": "toolu_m",
                          "tool_response": [{"type": "image", "data": "iVBORw0" * 2000, "mimeType": "image/png"}]},
            "posttool-native"),
        one("mcp large", {"tool_name": "mcp__srv__tool", "session_id": "eq-sess", "tool_use_id": "toolu_m",
                          "tool_input": {"q": 1}, "tool_response": [{"type": "text", "text": "w" * 6000}]},
            "posttool-native"),
        one("mcp cap configured", {"tool_name": "mcp__srv__tool", "session_id": "eq-sess",
                                   "tool_response": "ok"}, "fast", env={"MAX_MCP_OUTPUT_TOKENS": "1000"}),
        # Edit family
        one("edit", {"tool_name": "Edit", "session_id": "eq-sess", "tool_use_id": "toolu_e",
                     "tool_input": {"file_path": edited, "old_string": "a", "new_string": "b"},
                     "tool_response": {"filePath": edited, "structuredPatch": []}}, "posttool-native"),
        one("write with a large text response", {"tool_name": "Write", "session_id": "eq-sess",
                                                 "tool_use_id": "toolu_w", "tool_input": {"file_path": edited},
                                                 "tool_response": big_edit}, "posttool-native"),
        one("multiedit by an agent", {"tool_name": "MultiEdit", "session_id": "eq-sess", "agent_id": "agent-3",
                                      "tool_input": {"file_path": edited}}, "posttool-native"),
        one("edit of a missing file", {"tool_name": "Edit", "session_id": "eq-sess",
                                       "tool_input": {"file_path": missing}}, "fast"),
        one("edit, tool_input not a dict", {"tool_name": "Edit", "session_id": "eq-sess", "tool_input": ["x"]},
            "fast"),
        # Unusual payloads
        one("tool name not a str", {"tool_name": 5, "session_id": "eq-sess"}, "fast"),
        one("session id with a space", {"tool_name": "Read", "session_id": "bad id", "tool_response": "x"}, "fast"),
        one("lone surrogate", b'{"tool_name": "Read", "session_id": "eq-sess", "tool_response": "a\\ud800b"}',
            "fast"),
        one("non-ascii output", {"tool_name": "Read", "session_id": "eq-sess", "tool_use_id": "toolu_u",
                                 "tool_response": "Ошибка: файл не найден, 错误：失败 ✓"}, "posttool-native"),
        one("duplicate keys", b'{"tool_name": "WebFetch", "tool_name": "Glob", "session_id": "eq-sess",'
                              b' "tool_response": {"filenames": []}}', "posttool-native"),
    ] + archive_payloads(one, seq) + refresh_payloads(one) + bash_gate_payloads(one, seq) + builtin_payloads(one, seq) \
        + tick_payloads(one, seq) \
        + first_read_marker_payloads(one, seq) \
        + custom_redaction_payloads(one)


def first_read_marker_payloads(one, seq):
    """Edits of a file with a shadow_fr:/active_fr: first-read marker
    (read_cache._resolve_first_read_shadow_on_edit): the first_read_edit_followup
    event, the resolved marker, a corrupt marker cleared, and the markers whose
    outcome the native path leaves to Python."""
    import sqlite3
    edited = SHARED["edited"].resolve()

    def seed(markers, row=False):
        def setup(home):
            store = home / "snap" / "session-store"
            store.mkdir(parents=True, exist_ok=True)
            conn = sqlite3.connect(store / "eq-sess.db")
            conn.executescript(
                "CREATE TABLE file_reads (file_path TEXT PRIMARY KEY, mtime_ns INTEGER NOT NULL,"
                " size_bytes INTEGER NOT NULL, ranges_seen TEXT NOT NULL DEFAULT '[]',"
                " tokens_est INTEGER NOT NULL DEFAULT 0, read_count INTEGER NOT NULL DEFAULT 1, content_hash TEXT,"
                " last_access REAL NOT NULL, last_replacement_fingerprint TEXT DEFAULT '',"
                " last_replacement_type TEXT DEFAULT '', repeat_replacement_count INTEGER DEFAULT 0,"
                " last_structure_reason TEXT DEFAULT '', last_structure_confidence REAL DEFAULT 0.0,"
                " last_tool_use_id TEXT DEFAULT '', delta_debit_tokens INTEGER NOT NULL DEFAULT 0);"
                "CREATE TABLE cached_content (file_path TEXT PRIMARY KEY, content TEXT NOT NULL,"
                " content_hash TEXT NOT NULL, cached_at REAL NOT NULL);"
                "CREATE TABLE session_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);")
            if row:
                conn.execute("INSERT INTO file_reads VALUES (?, 1, 10, '[[1, 5]]', 3, 2, 'oldhash', 1.5, 'fp', 'outline',"
                             " 2, 'reason', 0.7, 'toolu_prev', 40)", (str(edited),))
            for kind, value in markers:
                conn.execute("INSERT INTO session_meta VALUES (?, ?)", (f"{kind}:{edited}", value))
            conn.commit()
            conn.close()
        return setup

    def marker(**fields):
        # ts is older than FX_REL_WINDOW on purpose: fx_rel_times turns any REAL
        # literal inside the window into <now-N> (and the replay would rewrite it).
        return json.dumps(dict({"ts": 1500000000.123456, "lang": "python", "band": "16-64KB", "ratio": 0.5,
                                "resolved": 0}, **fields))

    edit = {"tool_name": "Edit", "session_id": "eq-sess", "tool_use_id": "toolu_fr",
            "tool_input": {"file_path": str(edited), "old_string": "a", "new_string": "b"},
            "tool_response": {"filePath": str(edited), "structuredPatch": []}}
    return [
        one("edit with a shadow first-read marker", edit, "posttool-native", seed([("shadow_fr", marker())])),
        one("edit with an active first-read marker", edit, "posttool-native",
            seed([("active_fr", marker(lang="go", band="64KB+"))])),
        one("edit with both markers and a read-cache row", edit, "posttool-native",
            seed([("shadow_fr", marker()), ("active_fr", marker(band=None))], row=True)),
        one("edit with a marker without lang or band", edit, "posttool-native",
            seed([("shadow_fr", json.dumps({"ts": 1.5, "resolved": 0}))])),
        one("edit with a resolved marker", edit, "posttool-native", seed([("shadow_fr", marker(resolved=1))])),
        one("edit with a corrupt marker", edit, "posttool-native", seed([("shadow_fr", "{broken")])),
        one("edit with a marker that is not a dict", edit, "posttool-native", seed([("shadow_fr", "[1, 2]")])),
        one("edit with a marker, lang not a str", edit, "fast", seed([("shadow_fr", marker(lang=3))])),
        seq("two edits with a marker (counted once)", [edit, edit], "posttool-native",
            seed([("shadow_fr", marker())])),
    ]


def custom_redaction_payloads(one):
    """Custom redact patterns (credential_patterns._custom_state): a pattern
    file with cached probe verdicts loads natively and redacts before the
    built-ins; the same file without a cached probe is Python's (it probes
    once); the file named by the settings.json env block; a file holding only
    a built-in's own regex (a duplicate, nothing to probe)."""
    import hashlib
    edited = str(SHARED["edited"])
    mine = {"patterns": [{"regex": "MYCO-[0-9]{8}", "label": "MyCo [id]"},
                         {"regex": "(?P<keep>tok=)[A-Z]{10,}", "label": "tok"},
                         {"regex": "secret-[a-z]{6,}", "ignore_case": True}]}
    cached = {"1": None, "2": None, "3": None}
    command = "curl https://example.com/api -d MYCO-12345678 -d tok=ABCDEFGHIJKL"
    read = {"tool_name": "Read", "session_id": "eq-sess", "tool_use_id": "toolu_r", "tool_input": {"file_path": edited},
            "tool_response": {"type": "text", "file": {
                "filePath": edited, "content": "id MYCO-12345678 and SECRET-abcdefg\n" + "y = 2\n" * 2000,
                "numLines": 2001, "startLine": 1, "totalLines": 2001}}}

    def seed(patterns, verdicts=None, settings=False):
        def setup(home):
            tdir = home / ".claude" / "token-optimizer"
            tdir.mkdir(parents=True, exist_ok=True)
            text = json.dumps(patterns)
            target = home / "mine.json" if settings else tdir / "redact-patterns.json"
            target.write_bytes(text.encode("utf-8"))
            if settings:
                (home / ".claude" / "settings.json").write_text(
                    json.dumps({"env": {"TOKEN_OPTIMIZER_REDACT_PATTERNS_FILE": str(target)}}), encoding="utf-8")
            if verdicts is not None:
                digest = hashlib.sha256(text.encode("utf-8")).hexdigest()
                (tdir / "redact-probe-cache.json").write_text(json.dumps(
                    {digest: {"verdicts": verdicts, "complete": True, "probed_at": "2026-01-01T00:00:00+00:00"}}),
                    encoding="utf-8")
        return setup

    return [
        one("custom patterns in a bash command", bash_payload(command, "{\"ok\": true}"), "posttool-native",
            seed(mine, cached)),
        one("custom patterns in a large read", read, "posttool-native", seed(mine, cached)),
        one("custom patterns from the settings env block", bash_payload(command, "{\"ok\": true}"),
            "posttool-native", seed(mine, cached, settings=True)),
        one("custom patterns without a cached probe", bash_payload(command, "{\"ok\": true}"), "fast", seed(mine)),
        one("custom file holding only a built-in regex", bash_payload(command, "{\"ok\": true}"), "posttool-native",
            seed({"patterns": ["AKIA[0-9A-Z]{16}"]})),
    ]


def tick_payloads(one, seq):
    """Due quality ticks: quality_cache_gate's expired path inside the runner
    (the throttle marker and the quality cache are 5 minutes old). A small Bash
    call carries the payload, so the runner's other handlers run beside it.
    The transcript lives in the scenario's own home (<home:json>), under the
    session-log root a checkpoint is confined to."""
    sid = "eq-tick"
    scripts = SHARED["scripts"]

    def at(stem=sid):
        return f"<home:json>/.claude/projects/proj/{stem}.jsonl"

    def call(stem=sid, command="ls", stdout="a\nb\n", **extra):
        return bash_payload(command, stdout, sid=sid, transcript_path=at(stem), **extra)

    def setup(lines, cache=None, age=300, trends=False, stem=sid, transcript=True):
        def go(home):
            proj = home / ".claude" / "projects" / "proj"
            proj.mkdir(parents=True, exist_ok=True)
            if transcript:
                (proj / f"{stem}.jsonl").write_text("".join(json.dumps(r) + "\n" for r in lines), encoding="utf-8")
            qdir = home / ".claude" / "token-optimizer"
            qdir.mkdir(parents=True, exist_ok=True)
            cache_file = qdir / f"quality-cache-{stem}.json"
            cache_file.write_text(json.dumps(cache if cache is not None else {"score": 90}), encoding="utf-8")
            marker = qdir / f".quality-cache-throttle-{stem}"
            marker.write_text("")
            stamp = time.time() - age
            for f in (cache_file, marker):
                os.utime(f, (stamp, stamp))
            if trends:
                env = {k: v for k, v in os.environ.items() if not k.startswith(("TOKEN_OPTIMIZER", "CLAUDE", "PYTHON"))}
                env.update(TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"), USERPROFILE=str(home), HOME=str(home))
                subprocess.run([sys.executable, "-c", "import sys; sys.path.insert(0, sys.argv[1]); import measure;"
                                " measure._init_trends_db().close()", str(scripts)],
                               env=env, check=True, capture_output=True, timeout=120)
        return go

    def usage(inp, cache_read=0, out=200):
        return {"input_tokens": inp, "cache_read_input_tokens": cache_read, "cache_creation_input_tokens": 0,
                "output_tokens": out}

    def user(text, t):
        return {"type": "user", "timestamp": f"2026-11-30T10:{t // 60:02d}:{t % 60:02d}.000Z",
                "message": {"content": text}}

    def assistant(text, t, tokens, **extra):
        return {"type": "assistant", "timestamp": f"2026-11-30T10:{t // 60:02d}:{t % 60:02d}.500Z",
                "message": {"model": "claude-opus-5-5", "content": [{"type": "text", "text": text}] + extra.pop("blocks", []),
                            "usage": tokens}, **extra}

    short = [user("run the build", 0), assistant("Running it now.", 5, usage(1200, 8000, 50))]
    heavy = [user("port the parser", 0), assistant("We decided to use Go because it is faster.", 5, usage(150000, 60000)),
             user("now run the tests please", 30), assistant("Running the tests.", 40, usage(152000, 62000))]
    retries = [user("run the build", 0)]
    for i in range(1, 4):
        retries.append(assistant("", i, usage(1000 + i, 5000), blocks=[{"type": "tool_use", "id": f"b{i}", "name": "Bash",
                                                                       "input": {"command": f"make {i}"}}]))
        retries.append({"type": "user", "timestamp": f"2026-11-30T10:00:0{i}.800Z",
                        "message": {"content": [{"type": "tool_result", "tool_use_id": f"b{i}",
                                                 "content": "error: boom", "is_error": True}]}})
    grep_30k = "".join("src/module_{:04d}.py:42:    value = compute_something(arg_a, arg_b)\n".format(i) for i in range(460))
    return [
        one("quality tick, short session", call(), "posttool-native", setup(short)),
        one("quality tick, an old cache that holds only a score", call(), "posttool-native",
            setup(short, cache={"score": 55, "last_measured_score": 55})),
        one("quality tick, transcript missing", call(stem="eq-gone"), "posttool-native", setup(short, stem="eq-gone",
                                                                                           transcript=False)),
        one("quality tick, 20 percent fill takes a progressive checkpoint", call(), "posttool-native", setup(heavy)),
        one("quality tick, retry loop warns", call(), "posttool-native", setup(retries, trends=True)),
        one("quality tick, loop warning merged with a Bash compression",
            call(command="grep -rn compute_something src", stdout=grep_30k), "posttool-native",
            setup(retries, trends=True)),
        seq("quality tick twice (the second is throttled)", [call(), call()], "posttool-native", setup(short)),
        # The marker is 115-120 s old: neither certainly idle nor certainly due. Python's gate looks a moment
        # later (still young, a few seconds of slack); Go decides at the quality handler's turn.
        one("quality tick, marker inside the margin band", call(), "posttool-native", setup(short, age=115.5)),
        one("quality tick, margin band with a heavy session", call(), "posttool-native", setup(heavy, age=115.5)),
        one("quality tick, progressive checkpoints off", call(), "posttool-native", setup(heavy),
            env={"TOKEN_OPTIMIZER_PROGRESSIVE_CHECKPOINTS": "0"}),
        one("quality tick, feature switch off", call(), "posttool-native", setup(retries, trends=True),
            env={"TOKEN_OPTIMIZER_LOOP_DETECTION": "0"}),
    ]


def builtin_grep_content():
    """Multi-file Grep content the builtin compressor shortens (also written
    to the shared transcript as a result the host kept in full)."""
    return "\n".join(f"src/components/very_long_directory_name/module_{f:02d}/file_with_a_long_name.py:{k + 1}:"
                     f"    value = compute_something(argument_{k})" for f in range(30) for k in range(2))


def builtin_payloads(one, seq):
    """Grep/Glob results of 4096+ chars: archived, then replaced through
    builtin_tool_compress (content, count and files_with_matches modes, Glob),
    with the passthrough cases, the version gate, the opt-out env, the
    savings row and archive_verify's pending row, and the session self-disable
    after the transcript shows the host kept a replacement in full."""
    transcript = str(SHARED["transcript"])
    content = builtin_grep_content()

    def grep(tuid, response, tool_input=None, **extra):
        return dict({"hook_event_name": "PostToolUse", "tool_name": "Grep", "session_id": "eq-sess", "tool_use_id": tuid,
                     "transcript_path": transcript, "tool_input": tool_input or {"pattern": "compute"},
                     "tool_response": response}, **extra)

    multi = {"mode": "content", "numFiles": 30, "filenames": [], "content": content, "numLines": 60, "numMatches": 60}
    long_lines = "\n".join(f"lib/pkg_{f}/mod.py:{k}:    " + "token_" * 40 + ("api_key=AKIAIOSFODNN7EXAMPLE" if f == 3 else "")
                           for f in range(12) for k in range(3))
    counts = "\n".join(f"src/pkg_{i % 3}/deeply/nested/module_name_{i:03d}.py:{i % 7 + 1}" for i in range(300))
    names = [f"/repo/src/components/feature_{i % 4}/Component{i:03d}.tsx" for i in range(200)]
    single = "\n".join(f"src/only/file.py:{i}:    value = compute_something(argument_{i})" + " pad" * 10 for i in range(80))
    glob = {"filenames": names, "durationMs": 12, "numFiles": 200, "truncated": False}
    return [
        one("grep builtin content", grep("toolu_eq_b1", multi), "posttool-native"),
        one("grep builtin long lines and a credential", grep("toolu_eq_b2", dict(multi, content=long_lines, numFiles=12,
                                                                                    numMatches=36)), "posttool-native"),
        one("grep builtin count", grep("toolu_eq_b3", {"mode": "count", "numFiles": 300, "filenames": [],
                                                       "content": counts, "numMatches": 1200}), "posttool-native"),
        one("grep builtin files_with_matches", grep("toolu_eq_b4", {"mode": "files_with_matches", "filenames": names,
                                                                    "numFiles": 200}), "posttool-native"),
        one("grep builtin with -C", grep("toolu_eq_b5", multi, {"pattern": "compute", "-C": 2}), "posttool-native"),
        one("grep builtin single file", grep("toolu_eq_b6", dict(multi, content=single, numFiles=1)), "posttool-native"),
        one("glob builtin", dict(grep("toolu_eq_b7", glob, {"pattern": "**/*.tsx"}), tool_name="Glob"), "posttool-native"),
        one("glob builtin truncated with a total", dict(grep("toolu_eq_b8", dict(glob, truncated=True, totalMatches=500),
                                                             {"pattern": "**/*.tsx"}), tool_name="Glob"), "posttool-native"),
        one("grep builtin, old Claude Code", grep("toolu_eq_b9", multi), "posttool-native",
            env={"CLAUDE_CODE_VERSION": "2.0.5"}),
        one("grep builtin, no updatedToolOutput", grep("toolu_eq_b10", multi), "posttool-native",
            env={"TOKEN_OPTIMIZER_NO_UPDATED_TOOL_OUTPUT": "1"}),
        seq("grep builtin, host kept the replacement in full", [grep("toolu_eq_gfull", multi), grep("toolu_eq_g2", multi),
                                                                 grep("toolu_eq_g3", multi)], "posttool-native"),
    ]


def bash_gate_payloads(one, seq):
    """Bash stdout of 100+ characters ending at an early bash_compress gate
    (already compressed, explicit output limit, deliberate content read)."""
    log = "".join(f"2026-11-29T10:{i % 60:02d}:00Z INFO worker-{i % 4} processed batch {i} in {i * 7 % 900}ms\n"
                  for i in range(400))
    json_doc = json.dumps({"items": [{"id": i, "name": f"item-{i}", "tags": ["a", "b"]} for i in range(80)]}, indent=2)
    archived = ("src/a.py:1:x\n" * 20) + "\n[Full result archived (40,000 chars) — saved to disk, not lost.\n]"
    return [
        one("bash tail -n of a log", bash_payload("tail -n 400 logs/worker.log", log), "posttool-native"),
        one("bash git log | head -n", bash_payload("git log --oneline | head -n 30",
                                                   "".join(f"{i:07x} Fix thing {i}\n" for i in range(30))),
            "posttool-native"),
        one("bash sed -n range", bash_payload("sed -n '1,120p' src/app.py", "".join(
            f"def f{i}():\n    return {i}\n" for i in range(60))), "posttool-native"),
        one("bash jq dump", bash_payload("jq . data.json", json_doc), "posttool-native"),
        one("bash python -c dump", bash_payload('python3 -c "import json; print(json.dumps(list(range(500))))"',
                                                json.dumps(list(range(500)))), "posttool-native"),
        one("bash already compressed", bash_payload("rg -n x src", archived), "posttool-native"),
        one("bash cat without cwd (deliberate read)", bash_payload("cat src/app.py", "x = 1\n" * 40), "posttool-native"),
        one("bash git status without headers", bash_payload("git status", "\n".join(
            f"\tmodified:   src/file_{i}.py" for i in range(40))), "posttool-native"),
        seq("bash tail -n streak", [bash_payload("tail -n 400 logs/worker.log", log)] * 3, "posttool-native"),
        # mixed output: two producers in one command (unsafe_compound_output)
        one("bash git status && git log", bash_payload(
            "git status && git log -5",
            "On branch main\nChanges not staged for commit:\n" + "".join(
                f"\tmodified:   src/mod_{i}.py\n" for i in range(12)) + "".join(
                f"commit {i:040x}\nAuthor: Dev <d@example.com>\n\n    change {i}\n\n" for i in range(5))),
            "posttool-native"),
        one("bash ls; pytest", bash_payload("ls tests; pytest -q", "test_a.py\ntest_b.py\n" + "." * 120 + "\n2 passed in 0.12s\n"),
            "posttool-native"),
        one("bash echo label && pytest (no pattern)", bash_payload(
            "echo START && pytest -q", "START\n" + "." * 150 + "\n150 passed in 1.2s\n"), "posttool-native"),
        one("bash npm install && npm run build", bash_payload(
            "npm install && npm run build",
            "added 812 packages, and audited 813 packages in 14s\n\n" + "".join(
                f"vite v5.4.{i} building for production...\n" for i in range(10)) + "found 0 vulnerabilities\n"),
            "posttool-native"),
        # not read-only, no compressor takes it: coverage not_read_only/<category>
        one("bash curl json", bash_payload("curl -s https://api.example.com/v1/items", json.dumps(
            [{"id": i, "name": f"item {i}"} for i in range(40)])), "posttool-native"),
        one("bash make install (short)", bash_payload("make install PREFIX=/opt/x", "".join(
            f"install -m 0755 bin/tool{i} /opt/x/bin\n" for i in range(12))), "posttool-native"),
        one("bash kubectl apply", bash_payload("kubectl apply -f k8s/", "".join(
            f"deployment.apps/service-{i} configured\n" for i in range(40))), "posttool-native"),
        one("bash ruby script", bash_payload("ruby scripts/report.rb", "".join(
            f"row {i}: total={i * 3}\n" for i in range(60))), "posttool-native"),
        one("bash git push", bash_payload("git push origin main", "To github.com:x/y.git\n" + "".join(
            f"remote: Resolving deltas: {i}%\n" for i in range(0, 100, 10)) + "   abc123..def456  main -> main\n"),
            "posttool-native"),
        one("bash npm run build", bash_payload("npm run build", "".join(
            f"vite v5.4.0 building for production... {i}\n" for i in range(40))), "posttool-native"),
        one("bash terraform apply", bash_payload("terraform apply -auto-approve", "".join(
            f"aws_instance.web[{i}]: Creating...\n" for i in range(40))), "posttool-native"),
        one("bash git status short", bash_payload("git status", "On branch main\n" + "".join(
            f"\tmodified:   src/file_{i}.py\n" for i in range(20))), "posttool-native"),
    ] + git_compress_payloads(one, seq) + [
        # read-only, stopped before compression (failed_command / error_words)
        one("bash git log with fatal stderr", bash_payload("git log --oneline main..feature", "".join(
            f"{i:07x} commit subject {i}\n" for i in range(150)), "fatal: ambiguous argument 'feature'"),
            "posttool-native"),
        one("bash pytest failures", bash_payload("pytest -q tests", "".join(
            (f"FAILED tests/test_mod.py::test_case_{i} - AssertionError: assert {i} == {i + 1}\n" if i % 3 == 0
             else f"tests/test_mod.py::test_case_{i} PASSED\n") for i in range(60)) + "20 failed, 40 passed in 3.21s\n"),
            "posttool-native"),
        one("bash cargo test compile errors", bash_payload("cargo test", "".join(
            f"error: could not compile `crate_{i}` due to previous error\n   Compiling dep_{i} v0.1.{i}\n"
            for i in range(15))), "posttool-native"),
        one("bash exit code in string response", dict(bash_payload("git diff HEAD~3", ""),
                                                      tool_response="Error: Exit code 1\n" + "".join(
                                                          f"+line {i}\n" for i in range(80))), "posttool-native"),
        one("bash rg search hits with error words", bash_payload("rg -n 'error:' src", "".join(
            f"src/mod_{i}.py:{i}:    raise ValueError('error: bad input {i}')\n" for i in range(60))), "posttool-native"),
    ] + search_generic_payloads(one, seq)


def search_generic_payloads(one, seq):
    """search_results (grouping, per-file caps, the 20-file cap, noisy-folder
    folding, non-file lines) and commands with no pattern (generic head/tail,
    stack traces, short output returned as is)."""
    many = "".join(f"src/pkg_{f}/mod.py:{k * 7 + 1}:    value = compute(arg_{k})\n" for f in range(30) for k in range(4))
    noisy = ("".join(f"src/app_{i}.js:{i + 1}:import x from 'lib'\n" for i in range(10))
             + "".join(f"node_modules/lib_{i}/index.js:{i + 3}:import x from 'lib'\n" for i in range(25))
             + "".join(f"dist/bundle_{i}.min.js:1:import x from 'lib'\n" for i in range(5))
             + "package-lock.json:120:    \"lib\": \"1.0.0\"\nweb/yarn.lock:40:lib@1.0.0\n"
             + "Binary file assets/logo.png matches\n"
             + "".join(f"rg: dir_{i}: Permission denied (os error 13)\n" for i in range(3)))
    targeted = "".join(f"node_modules/lib_{i}/index.js:{i + 3}:import x from 'lib'\n" for i in range(40))
    ps = "USER  PID %CPU %MEM COMMAND\n" + "".join(
        f"dev  {1000 + i:5d}  0.{i % 10}  1.{i % 7} /usr/bin/worker --id {i} --queue jobs-{i % 5}\n" for i in range(80))
    trace = ("Starting job\n" + "Exception in thread \"main\" java.lang.IllegalStateException: boom\n"
             + "".join(f"\tat com.example.mod{i}.Svc.run(Svc.java:{i + 10})\n" for i in range(40))
             + "Caused by: java.io.IOException: disk\n" + "".join(
                 f"\tat com.example.io{i}.Disk.write(Disk.java:{i + 3})\n" for i in range(10)))
    return [
        one("bash grep 120 hits in 30 files", bash_payload("grep -rn compute src", many), "posttool-native"),
        one("bash rg noisy folders folded", bash_payload("rg -n \"import x\" .", noisy), "posttool-native"),
        one("bash rg node_modules targeted", bash_payload("rg -n \"import x\" node_modules/", targeted),
            "posttool-native"),
        one("bash ps aux (generic head/tail)", bash_payload("ps aux", ps), "posttool-native"),
        one("bash java stack trace (no pattern)", bash_payload("git stash show -p", trace), "posttool-native"),
    ] + listing_payloads(one, seq)


def listing_payloads(one, seq):
    """The listing and log handlers: ls (long format, spaces, symlinks), list
    (pip list, docker ps, npm ls tree), tree depth, du, journalctl duplicate
    runs and sqlite3 result sets; find still goes to Python."""
    ls = "total 480\n" + "".join(
        f"-rw-r--r--  1 dev staff  {i * 97:5d} Nov 29 10:00 Report {i:03d}.txt\n" for i in range(55)) + (
        "lrwxrwxrwx  1 dev staff     12 Nov 29 10:00 latest -> Report 054.txt\n")
    pip = "Package    Version\n---------- -------\n" + "".join(f"pkg{i:<7d} 1.{i}.0\n" for i in range(40))
    docker = "CONTAINER ID   IMAGE          COMMAND   STATUS   NAMES\n" + "".join(
        f"{i:012x}   app:{i}   \"run\"     Up       svc_{i}\n" for i in range(30))
    npm_ls = "app@1.0.0 /repo\n" + "".join(f"├── dep-{i}@1.{i}.0\n" for i in range(30)) + "└── last@2.0.0\n"
    tree = "src\n" + "".join(f"├── d{i}\n│   └── e{i}\n│       └── deep_{i}.py\n" for i in range(30)) + (
        "\n60 directories, 30 files\n")
    du = "".join(f"{i * 4}K\tdir_{i}\n" for i in range(30)) + "120K\ttotal\n"
    journal = ("".join("Nov 29 10:00:01 host app[42]: heartbeat ok\n" for _ in range(30))
               + "".join(f"Nov 29 10:01:{i:02d} host app[42]: request {i} served\n" for i in range(10)))
    sqlite = "id|name\n--|----\n" + "".join(f"{i}|row {i}\n" for i in range(60))
    find = "".join(f"./src/pkg_{i % 6}/mod_{i}.py\n" for i in range(60))
    return [
        one("bash ls -la with spaces and a symlink", bash_payload("ls -la docs", ls), "posttool-native"),
        one("bash pip list", bash_payload("pip list", pip), "posttool-native"),
        one("bash docker ps", bash_payload("docker ps", docker), "posttool-native"),
        one("bash npm ls tree", bash_payload("npm ls", npm_ls), "posttool-native"),
        one("bash tree", bash_payload("tree src", tree), "posttool-native"),
        one("bash du", bash_payload("du -sh *", du), "posttool-native"),
        one("bash journalctl duplicates", bash_payload("journalctl -u app --no-pager", journal), "posttool-native"),
        one("bash sqlite3 rows", bash_payload("sqlite3 app.db 'select id, name from t'", sqlite), "posttool-native"),
        one("bash find", bash_payload("find . -type f", find), "posttool-native"),
    ] + find_payloads(one) + misc_payloads(one) + pipe_payloads(one) + cat_payloads(one, seq)


def cat_payloads(one, seq):
    """Bare `cat <file>` re-reads (hook_try_cat_reread): the first full read is
    recorded in file_reads, an unchanged second one becomes a note with an
    archived original; small files, missing files and other shapes keep the
    output; a compaction boundary in the transcript goes to Python."""
    work = SHARED["big"].parent
    big = SHARED["big"].read_text(encoding="utf-8")

    def cat(command, stdout, tuid, transcript=None, **extra):
        return bash_payload(command, stdout, tool_use_id=tuid, cwd=str(work),
                            transcript_path=str(transcript or SHARED["transcript"]), **extra)

    return [
        one("bash cat first full read", cat("cat big.py", big, "toolu_cat1"), "posttool-native"),
        seq("bash cat unchanged re-read", [cat("cat big.py", big, "toolu_cat1"), cat("cat big.py", big, "toolu_cat2")],
            "posttool-native"),
        seq("bash cat same tool_use_id twice", [cat("cat big.py", big, "toolu_cat1"), cat("cat big.py", big, "toolu_cat1")],
            "posttool-native"),
        # (relative cd: a path in the command would change the archive key between machines)
        seq("bash cd && cat re-read", [cat("cd . && cat big.py", big, "toolu_cat1"),
                                       cat("cat -- big.py", big, "toolu_cat2")], "posttool-native"),
        one("bash cat small file", cat("cat edited.py", "x = 1\n" * 30, "toolu_cat3"), "posttool-native"),
        one("bash cat missing file", cat("cat missing.py", big, "toolu_cat4"), "posttool-native"),
        one("bash cat with stderr", cat("cat big.py", big, "toolu_cat5", tool_response={
            "stdout": big, "stderr": "warning", "interrupted": False, "isImage": False}), "posttool-native"),
        one("bash cat after a compaction goes to python", cat("cat big.py", big, "toolu_cat6", SHARED["compacted"]), "fast"),
    ]


def pipe_payloads(one):
    """Not read-only commands that are safe pipelines or harmless-prefix
    chains (classify_safe_pipeline): compressed as their producer, archived
    with a pointer (coverage compressed/pipe_compress), or falling through to
    the not_read_only row; eligible-effective shapes run the read-only path on
    their effective command (shadow mode goes to Python)."""
    out = git_compress_outputs()
    paths = "".join(f"./src/pkg_{i % 6}/mod_{i}.py\n" for i in range(60))
    ps = "CONTAINER ID   IMAGE   NAMES\n" + "".join(f"{i:012x}   app:{i}   svc_{i}\n" for i in range(30))
    pods = "NAME READY STATUS\n" + "".join(f"pod-{i} 1/1 Running\n" for i in range(30))
    grep = "".join(f"src/pkg_{i // 4}/mod.py:{(i % 4) * 7 + 1}:    value = compute(arg_{i % 4})\n" for i in range(120))
    return [
        one("bash pipe: cd && git log", bash_payload("cd /repo && git log -60", out["git log -60"]), "posttool-native"),
        one("bash pipe: cd && find", bash_payload("cd /repo && find . -type f", paths), "posttool-native"),
        one("bash pipe: cd && docker ps | sort", bash_payload("cd /repo && docker ps | sort", ps), "posttool-native"),
        one("bash pipe: cd && kubectl get pods", bash_payload("cd /repo && kubectl get pods", pods), "posttool-native"),
        one("bash pipe: cd && git log with stderr", bash_payload("cd /repo && git log -60", out["git log -60"],
                                                                "warning: refname is ambiguous"), "posttool-native"),
        # eligible_effective: the read-only path runs on the effective command.
        one("bash eff: cd && rg", bash_payload("cd /repo && rg -n compute src", grep), "posttool-native"),
        one("bash eff: cd && git diff", bash_payload("cd /repo && git diff", out["git diff"]), "posttool-native"),
        one("bash eff: env prefix && git status", bash_payload("cd /repo && LC_ALL=C git status", out["git status"]),
            "posttool-native"),
        one("bash eff: git -C diff --stat", bash_payload("cd /repo && git -C sub diff --stat", out["git diff --stat"]),
            "posttool-native"),
        one("bash eff: cd && short rg error", bash_payload("cd /repo && rg -n compute src", "", "rg: src: No such file"),
            "posttool-native"),
        one("bash eff: shadow mode goes to python", bash_payload("cd /repo && rg -n compute src", grep), "fast",
            env={"TOKEN_OPTIMIZER_POST_RUN_CLASSIFY": "shadow"}),
        one("bash eff: classify off", bash_payload("cd /repo && rg -n compute src", grep), "posttool-native",
            env={"TOKEN_OPTIMIZER_POST_RUN_CLASSIFY": "off"}),
    ]


def misc_payloads(one):
    """lint (rule-code grouping, blocklisted codes, file list), csv, k8s
    (get table, describe with collapsed blocks and kept secret env refs) and
    cloud CLIs; docker inspect (JSON) still goes to Python."""
    ruff = ("".join(f"src/m{i}.py:{i + 1}:1: F401 `os` imported but unused\n" for i in range(20))
            + "".join(f"src/long_{i}.py:{i + 3}:80: E501 Line too long (99 > 79) see CVE2024 HTTP404\n" for i in range(8))
            + "".join(f"lib/w{i}.py:1:1: W291 Trailing whitespace\n" for i in range(3))
            + "".join(f"tools/c{i}.py:{i}:1: C901 `f{i}` is too complex (12 > 10)\n" for i in range(4))
            + "Found 35 issues.\n[*] 23 fixable with the `--fix` option.\n")
    eslint = "".join(f"/repo/src/m{i}.js\n  {i + 1}:5  warn  Unexpected console statement  no-console\n\n"
                     for i in range(30)) + "✖ 30 problems (0 errors, 30 warnings)\n"
    csv = "id,name,city\n" + "".join(f"{i},row {i},city_{i % 7}\n" for i in range(40))
    pods = "NAME          READY   STATUS    RESTARTS   AGE\n" + "".join(
        f"web-{i:<9d} 1/1     Running   0          {i}d\n" for i in range(40))
    describe = ("Name:         web-0\nNamespace:    default\nStatus:       Running\nAnnotations:\n"
                + "".join(f"              note/{i}: v\n" for i in range(20))
                + "Containers:\n  app:\n    Image: app:1\n    Environment:\n"
                + "".join(f"      VAR_{i}:  plain\n" for i in range(10))
                + "      DB_PASSWORD:  <set to the key 'pw' in secret 'db'>\n"
                + "Conditions:\n  Type   Status\n  Ready  True\n"
                + "Events:\n  Type    Reason  Age  From     Message\n  Normal  Pulled  1m   kubelet  ok\n")
    gcloud = "".join(f"vm-{i}  us-central1-a  e2-small  10.0.0.{i}  RUNNING\n" for i in range(40)) + (
        "vm-x  us-central1-a  e2-small  10.0.0.99  RUNNING\n" * 5)
    aws = "".join(f"2026-11-29 10:00:{i:02d}       {i * 100} obj_{i}.json\n" for i in range(40))
    inspect = json.dumps([{"Id": str(i), "Name": f"web-{i}", "State": {"Running": True}} for i in range(40)], indent=2)
    return [
        one("bash ruff check", bash_payload("ruff check src", ruff), "posttool-native"),
        one("bash eslint (grouped format)", bash_payload("eslint src", eslint), "posttool-native"),
        one("bash csvcut", bash_payload("csvcut -c 1,2,3 data.csv", csv), "posttool-native"),
        one("bash kubectl get pods", bash_payload("kubectl get pods", pods), "posttool-native"),
        one("bash kubectl describe", bash_payload("kubectl describe pod web-0", describe), "posttool-native"),
        one("bash gcloud list", bash_payload("gcloud compute instances list", gcloud), "posttool-native"),
        one("bash aws s3 ls", bash_payload("aws s3 ls s3://bucket", aws), "posttool-native"),
        one("bash docker inspect", bash_payload("docker inspect web", inspect), "posttool-native"),
    ] + json_payloads(one)


def json_payloads(one):
    """docker_output and json through the order-preserving json.loads port:
    duplicate keys, NaN/Infinity, -0, big exponents, escaped and raw
    non-ASCII (dumped with ensure_ascii=True for docker), invalid JSON
    falling back to the log compressor; lone surrogates go to Python."""
    bs = "\\"
    esc = '"caf' + bs + 'u00e9 ' + bs + 'ud83d' + bs + 'ude00"'
    odd = ('[{"Id": "a", "Id": "b", "N": NaN, "I": -Infinity, "Z": -0, "E": 1E400, "F": 2.50, "S": ' + esc
           + ', "R": "na' + chr(0xef) + 've", "Nested": {"k": [1, {"x": null}]}}' + ', {"Id": "c"}' * 30 + "]")
    obj = json.dumps({f"Key{i}": {"v": i} for i in range(25)}, indent=2)
    broken = "[" + '{"a": 1},\n' * 40 + "\n"
    lone = '[{"s": "' + bs + 'ud800"}' + ', {"s": "x"}' * 40 + "]"
    logs = "".join("2026-11-29 container started\n" for _ in range(30)) + "ready\n"
    return [
        one("bash docker inspect odd json", bash_payload("docker inspect web", odd), "posttool-native"),
        one("bash docker inspect object", bash_payload("docker inspect --type container web", obj), "posttool-native"),
        one("bash docker inspect broken json", bash_payload("docker inspect web", broken), "posttool-native"),
        one("bash docker exec logs", bash_payload("docker exec web journalctl -u app --no-pager", logs), "posttool-native"),
        one("bash docker inspect lone surrogate goes to python", bash_payload("docker inspect web", lone), "fast"),
    ]


def find_payloads(one):
    """_compress_find: noise-tree collapse, name searches (no collapse, wider
    groups), quoting of odd names with the recount check, absolute roots, a
    root inside a noise tree, and -print0/-exec lists left raw."""
    tree = (".\n./README.md\n" + "".join(f"./src/a_{i}.py\n" for i in range(30))
            + "./docs/x.md\n./docs/y.md\n" + "".join(f"./node_modules/lib_{i}/index.js\n" for i in range(20))
            + "".join(f"./.git/objects/{i:02x}/obj\n" for i in range(12)) + "".join(f"./tests/t_{i}.py\n" for i in range(5)))
    names = "".join(f"./pkg_{i % 4}/sub/test_{i}.py\n" for i in range(60))
    odd = "".join(f"./My Docs/it's report {i}.txt\n" for i in range(45))
    absolute = "".join(f"/srv/app/{d}/file_{i}.conf\n" for d in ("etc", "var") for i in range(25))
    inside = "".join(f"node_modules/lib/dist/f_{i}.js\n" for i in range(45))
    return [
        one("bash find with noise trees", bash_payload("find .", tree), "posttool-native"),
        one("bash find -name search", bash_payload("find . -name 'test_*.py'", names), "posttool-native"),
        one("bash find odd names", bash_payload("find . -type f", odd), "posttool-native"),
        one("bash find absolute root", bash_payload("find /srv/app -type f", absolute), "posttool-native"),
        one("bash find inside node_modules", bash_payload("find node_modules/lib -type f", inside), "posttool-native"),
        one("bash find -print0 stays raw", bash_payload("find . -type f -print0", names.replace("\n", "\0")),
            "posttool-native"),
    ]


def git_compress_outputs():
    """Realistic outputs of the git commands bash_compress has native handlers
    for (status, log, diff, diff --stat, ls-files)."""
    log60 = "".join(
        f"commit {i * 7919:040x}\nAuthor: Dev {i % 3} <dev{i % 3}@example.com>\n"
        f"Date:   Mon Nov {i % 28 + 1} 10:{i % 60:02d}:00 2026 +0100\n\n"
        f"    Change number {i}: adjust module {i % 9}\n\n" for i in range(60))
    oneline = "".join(f"{i * 7919:07x} Change number {i}\n" for i in range(80))
    diff = "".join(
        f"diff --git a/src/mod_{f}.py b/src/mod_{f}.py\nindex {f:07x}..{f + 1:07x} 100644\n"
        f"--- a/src/mod_{f}.py\n+++ b/src/mod_{f}.py\n@@ -1,18 +1,18 @@\n"
        + "".join(f" context line {k}\n-old value {k}\n+new value {k}\n" for k in range(6)) for f in range(12))
    stat = "".join(f" src/pkg/module_{i:02d}.py | {i * 3 + 1:3d} {'+' * (i % 20 + 1)}{'-' * (i % 5)}\n"
                   for i in range(30)) + " 30 files changed, 480 insertions(+), 60 deletions(-)\n"
    files = "".join(f"src/pkg_{i % 12}/module_{i:03d}.py\n" for i in range(300))
    status = ("On branch main\nYour branch is up to date with 'origin/main'.\n\nChanges to be committed:\n"
              "  (use \"git restore --staged <file>...\" to unstage)\n"
              + "".join(f"\tmodified:   src/staged_{i}.py\n" for i in range(15))
              + "\nChanges not staged for commit:\n  (use \"git add <file>...\" to update what will be committed)\n"
              "  (use \"git restore <file>...\" to discard changes in working directory)\n"
              + "".join(f"\tmodified:   src/unstaged_{i}.py\n" for i in range(25))
              + "\nUntracked files:\n  (use \"git add <file>...\" to include in what will be committed)\n"
              + "".join(f"\tnotes/draft_{i}.md\n" for i in range(20))
              + "\nno changes added to commit (use \"git add\" and/or \"git commit -a\")\n")
    return {"git log -60": log60, "git log --oneline -80": oneline, "git diff": diff, "git diff --stat": stat,
            "git ls-files": files, "git status": status}


def git_compress_payloads(one, seq):
    """Read-only git commands that reach a native git compressor: compressed
    with an archived original and an expand pointer, or under_10pct. Other
    compressor families still go to Python."""
    out = git_compress_outputs()
    return [one(f"bash compress {cmd}", bash_payload(cmd, text), "posttool-native") for cmd, text in out.items()] + [
        seq("bash compress git log twice", [bash_payload("git log -60", out["git log -60"])] * 2,
            "posttool-native"),
        one("bash compress, no updatedToolOutput", bash_payload("git diff", out["git diff"]), "posttool-native",
            env={"TOKEN_OPTIMIZER_NO_UPDATED_TOOL_OUTPUT": "1"}),
        one("bash ls -la", bash_payload("ls -la src", "".join(
            f"-rw-r--r--  1 dev staff  {i * 97:5d} Nov 29 10:00 module_{i:03d}.py\n" for i in range(60))),
            "posttool-native"),
    ] + test_runner_payloads(one) + package_install_payloads(one)


def package_install_payloads(one):
    """Package installers through the not-read-only build output branch
    (_try_build_output_compress with compress_package_install), and the
    generic build compressor when the installer one gives up."""
    pip = "".join(f"Collecting pkg{i}==1.{i}.0\n  Downloading pkg{i}-1.{i}.0-py3-none-any.whl (62 kB)\n"
                  f"     {'━' * 40} 62.6/62.6 kB 1.2 MB/s eta 0:00:00\n" for i in range(10)) + (
        "Installing collected packages: pkg0, pkg1\nSuccessfully installed "
        + " ".join(f"pkg{i}-1.{i}.0" for i in range(10)) + "\n")
    npm = "".join(f"reify:pkg{i}: timing reifyNode:node_modules/pkg{i} Completed in {i}ms\n" for i in range(30)) + (
        "\nadded 812 packages, and audited 813 packages in 14s\n\nfound 0 vulnerabilities\n")
    pnpm = "".join(f"Progress: resolved {i * 10}, reused {i * 9}, downloaded {i}, added {i}\n" for i in range(30)) + (
        "Packages: +120\n" + "+" * 60 + "\n\ndependencies:\n+ react 18.3.1\n+ zod 3.23.8\n\nDone in 4.2s\n")
    uv_sync = "Resolved 40 packages in 12ms\n" + "".join(f" + pkg{i}==1.{i}.0\n" for i in range(40))
    brew = ("==> Downloading https://ghcr.io/v2/homebrew/core/wget/manifests/1.24.5\n" + "#" * 72 + " 100.0%\n") * 6 + (
        "==> Pouring wget--1.24.5.arm64_sonoma.bottle.tar.gz\n" * 10
        + "==> Caveats\nwget is keg-only.\n\n==> Summary\n/opt/homebrew/Cellar/wget/1.24.5: 92 files, 4.5MB\n")
    return [
        one("bash pip install", bash_payload("pip install -r requirements.txt", pip), "posttool-native"),
        one("bash npm install (reify noise)", bash_payload("npm install", npm), "posttool-native"),
        one("bash pnpm install", bash_payload("pnpm install", pnpm), "posttool-native"),
        one("bash uv sync (nothing to collapse)", bash_payload("uv sync", uv_sync), "posttool-native"),
        one("bash brew install", bash_payload("brew install wget", brew), "posttool-native"),
    ] + build_tool_payloads(one)


def build_tool_payloads(one):
    """Build tools: the generic build_output_compress path (noise drop,
    identical and near-identical collapse, traceback frames, head/tail with
    the omitted-lines marker, shape fallback) and the read-only "build"
    pattern (_compress_build)."""
    cmake = ("".join(f"   Compiling dep_{i} v0.1.{i}\n" for i in range(30))
             + "".join(f"[{i:3d}%] Building C object CMakeFiles/app.dir/src/f_{i}.c.o\n" for i in range(100))
             + "".join(f"src/f_7.c:{12 + i * 10}:5: warning: unused variable 'x' [-Wunused-variable]\n" for i in range(4))
             + "[100%] Linking C executable app\n[100%] Built target app\n")
    gcc = "".join(f"gcc -O2 -c src/file_{i}.c -o build/file_{i}.o\n" for i in range(40))
    cargo = "".join(f"   Compiling crate_{i} v0.1.{i}\n" for i in range(40)) + (
        "    Finished `release` profile [optimized] target(s) in 12.31s\n")
    train = ("".join(f" {i * 3:3d}%|{'█' * (i // 3):<10}| {i * 3}/100 [00:0{i % 10}<00:10]\n" for i in range(30))
             + "Traceback (most recent call last):\n"
             + "".join(f"  File \"/repo/lib/mod_{i}.py\", line {i + 10}, in step_{i}\n    step_{i + 1}()\n" for i in range(6))
             + "ValueError: bad batch shape (32, 3)\n")
    vite = ("vite v5.4.0 building for production...\ntransforming...\n✓ 120 modules transformed.\n"
            + "".join(f"dist/assets/chunk-{i:03d}.js   {i + 10:3d}.5 kB │ gzip: {i + 3:2d}.1 kB\n" for i in range(30))
            + "✓ built in 2.31s\n")
    same = "Waiting for lock on build directory\n" * 30 + "Build finished\n"
    shape = ("".join(f"Building module_{i}\n" for i in range(10)) + "".join(f"step {i} done\n" for i in range(20))
             + "Finished in 3s\n")
    return [
        one("bash cmake build (noise, warnings, head/tail)", bash_payload("make -j8", cmake), "posttool-native"),
        one("bash make (nothing to collapse)", bash_payload("make all", gcc), "posttool-native"),
        one("bash cargo build", bash_payload("cargo build --release", cargo), "posttool-native"),
        one("bash python script traceback", bash_payload("python scripts/train.py", train), "posttool-native"),
        one("bash vite build (read-only build pattern)", bash_payload("vite build", vite), "posttool-native"),
        one("bash gradle identical lines", bash_payload("./gradlew build", same), "posttool-native"),
        one("bash build.sh shape fallback", bash_payload("./scripts/build.sh", shape), "posttool-native"),
        one("bash mypy notes", bash_payload("mypy src", "".join(
            f"src/a.py:{i}: note: Revealed type is \"builtins.int\"\n" for i in range(40))), "posttool-native"),
    ] + extra_compressor_payloads(one)


def extra_compressor_payloads(one):
    """command_compress_extra's dedicated compressors: gh run view --log,
    gh pr/run list, terraform/tofu plan and mypy overload dumps."""
    ghlog = ("".join(f"build\tSet up job\t2026-11-29T10:00:{i:02d}Z Current runner version: 2.3{i}\n" for i in range(20))
             + "".join(f"build\tRun actions/checkout@v4\t2026-11-29T10:00:30Z Syncing repository: x/y {i}\n" for i in range(8))
             + "test\tRun pytest\t2026-11-29T10:01:00Z E   assert 1 == 2\n"
             + "test\tRun pytest\t2026-11-29T10:01:01Z collected 3 items\n"
             + "##[group]Post job cleanup\nremoving temp files\n##[endgroup]\n" + "".join(f"other line {i}\n" for i in range(5)))
    prs = "".join(f"{i}\tFix thing {i}\tfeature-{i}\t{'FAILURE' if i % 9 == 4 else 'OPEN'}\t2026-11-29\n"
                  for i in range(40))
    runs = "".join(f"completed\t{'failure' if i % 7 == 3 else 'success'}\tCI\tmain\tpush\t{1000 + i}\t2m\t1d\n"
                   for i in range(30))
    tf = ("".join(f"aws_instance.web_{i}: Refreshing state... [id=i-{i}]\n" for i in range(10))
          + "\nTerraform will perform the following actions:\n\n  # aws_instance.web will be updated in-place\n"
          + '  ~ resource "aws_instance" "web" {\n      ~ instance_type = "t2.micro" -> "t3.micro"\n'
          + "".join(f'        tag_{i} = "v"\n' for i in range(12))
          + "        arn = (known after apply)\n        # (3 unchanged attributes hidden)\n    }\n\n"
          + "Plan: 0 to add, 1 to change, 0 to destroy.\n")
    mypy = ('a.py:1: error: No overload variant of "f" matches argument type "int"  [call-overload]\n'
            "a.py:1: note: Possible overload variants:\n" + "a.py:1: note:     def f(x: str) -> str\n" * 6
            + "".join(f"b.py:{i + 1}: note: Overload candidate {i}\n" for i in range(5))
            + "".join(f"c.py:{i + 1}: error: Incompatible types in assignment  [assignment]\n" for i in range(8))
            + "Found 9 errors in 3 files (checked 4 source files)\n")
    return [
        one("bash gh run view --log", bash_payload("gh run view 123 --log", ghlog), "posttool-native"),
        one("bash gh pr list", bash_payload("gh pr list --limit 40", prs), "posttool-native"),
        one("bash gh run list", bash_payload("gh run list", runs), "posttool-native"),
        one("bash terraform plan", bash_payload("terraform plan", tf), "posttool-native"),
        one("bash tofu plan", bash_payload("tofu plan -no-color", tf.replace("Terraform", "OpenTofu")), "posttool-native"),
        one("bash mypy overloads", bash_payload("mypy src", mypy), "posttool-native"),
    ]


def test_runner_payloads(one):
    """The test-runner compressors (_compress_pytest with go/cargo test,
    _compress_jest) on passing and failing output."""
    head = ("============================= test session starts ==============================\n"
            "platform linux -- Python 3.12.0, pytest-8.0.0\nrootdir: /repo\ncollected 300 items\n\n")
    pytest_pass = head + "".join(f"tests/test_mod_{i}.py {'.' * 25} [{(i + 1) * 8:3d}%]\n" for i in range(12)) + (
        "\n============================= 300 passed in 4.20s ==============================\n")
    pytest_fail = head + "".join(f"tests/test_mod_{i}.py ....\n" for i in range(8)) + (
        "=================================== FAILURES ===================================\n"
        "___ test_a ___\n    def test_a():\n>       assert 1 == 2\nE       assert 1 == 2\n\n"
        "tests/test_a.py:3: AssertionError\n"
        "=========================== short test summary info ============================\n"
        "FAILED tests/test_a.py::test_a - assert 1 == 2\n"
        "========================= 1 failed, 19 passed in 0.10s =========================\n")
    go_pass = "".join(f"=== RUN   TestCase{i}\n" + ("    case_test.go:12: some log\n        continuation\n" if i == 3 else "")
                      + f"--- PASS: TestCase{i} (0.00s)\n" for i in range(30)) + "PASS\nok  \texample.com/pkg\t0.120s\n"
    cargo = ("     Running unittests src/lib.rs (target/debug/deps/x-abc)\n\nrunning 30 tests\n"
             + "".join(f"test tests::t_{i} ... ok\n" for i in range(30))
             + "\ntest result: ok. 30 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.01s\n")
    jest = ("".join(f"PASS src/a{i}.test.js ({i * 7} ms)\n" for i in range(30))
            + "\nTest Suites: 30 passed, 30 total\nTests:       120 passed, 120 total\nTime:        2.3 s\n")
    mocha = "".join(f"  ✓ case {i} ({i}ms)\n" for i in range(30)) + "\n  30 passing (120ms)\n"
    tap = ("TAP version 13\n" + "".join(f"# Subtest: t {i}\nok {i + 1} - t {i}\n  ---\n  duration_ms: 0.5\n  ...\n"
                                      for i in range(20)) + "1..20\n# tests 20\n# pass 20\n# fail 0\n")
    return [
        one("bash pytest -q pass (short)", bash_payload("pytest -q", "." * 150 + "\n150 passed in 1.2s\n"),
            "posttool-native"),
        one("bash pytest pass", bash_payload("pytest", pytest_pass), "posttool-native"),
        one("bash pytest failures section", bash_payload("python -m pytest tests", pytest_fail), "posttool-native"),
        one("bash go test -v", bash_payload("go test -v ./...", go_pass), "posttool-native"),
        one("bash cargo test", bash_payload("cargo test", cargo), "posttool-native"),
        one("bash npx jest", bash_payload("npx jest", jest), "posttool-native"),
        one("bash npm test (mocha)", bash_payload("npm test", mocha), "posttool-native"),
        one("bash node --test (build output branch)", bash_payload("node --test", tap), "posttool-native"),
    ]


def refresh_payloads(one):
    """Edits of files the session has a read-cache row for (the refresh and
    delta path of read_cache.handle_invalidate)."""
    import sqlite3
    edited = SHARED["edited"].resolve()
    big = SHARED["big"].resolve()

    def seed(path, cached=None, read_count=2, epoch=None):
        def setup(home):
            store = home / "snap" / "session-store"
            store.mkdir(parents=True, exist_ok=True)
            conn = sqlite3.connect(store / "eq-sess.db")
            conn.executescript(
                "CREATE TABLE file_reads (file_path TEXT PRIMARY KEY, mtime_ns INTEGER NOT NULL,"
                " size_bytes INTEGER NOT NULL, ranges_seen TEXT NOT NULL DEFAULT '[]',"
                " tokens_est INTEGER NOT NULL DEFAULT 0, read_count INTEGER NOT NULL DEFAULT 1, content_hash TEXT,"
                " last_access REAL NOT NULL, last_replacement_fingerprint TEXT DEFAULT '',"
                " last_replacement_type TEXT DEFAULT '', repeat_replacement_count INTEGER DEFAULT 0,"
                " last_structure_reason TEXT DEFAULT '', last_structure_confidence REAL DEFAULT 0.0,"
                " last_tool_use_id TEXT DEFAULT '', delta_debit_tokens INTEGER NOT NULL DEFAULT 0);"
                "CREATE TABLE cached_content (file_path TEXT PRIMARY KEY, content TEXT NOT NULL,"
                " content_hash TEXT NOT NULL, cached_at REAL NOT NULL);"
                "CREATE TABLE session_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);")
            conn.execute("INSERT INTO file_reads VALUES (?, 1, 10, '[[1, 5]]', 3, ?, 'oldhash', 1.5, 'fp', 'outline',"
                         " 2, 'reason', 0.7, 'toolu_prev', 40)", (str(path), read_count))
            if cached is not None:
                conn.execute("INSERT INTO cached_content VALUES (?, ?, 'oldhash', 1.5)", (str(path), cached))
            if epoch is not None:
                conn.execute("INSERT INTO session_meta VALUES ('reset_epoch', ?)", (epoch,))
            conn.commit()
            conn.close()
        return setup

    def edit(path, **extra):
        return dict({"tool_name": "Edit", "session_id": "eq-sess", "tool_use_id": "toolu_e2",
                     "tool_input": {"file_path": str(path), "old_string": "a", "new_string": "b"},
                     "tool_response": {"filePath": str(path)}}, **extra)

    return [
        one("edit with a read-cache row", edit(edited), "posttool-native", seed(edited)),
        one("edit with cached content (delta)", edit(edited), "posttool-native", seed(edited, cached="x = 0\n")),
        one("edit, delta mode off", edit(edited), "posttool-native", seed(edited, cached="x = 0\n"),
            env={"TOKEN_OPTIMIZER_READ_CACHE_DELTA": "0"}),
        one("edit of a 60k file with cached content", edit(big), "posttool-native", seed(big, cached="old\n")),
        one("edit after a reset (epoch guard)", edit(edited), "posttool-native", seed(edited, epoch="3")),
        one("write by an agent with a row", dict(edit(edited), tool_name="Write", agent_id="agent-9"),
            "posttool-native"),
    ]


def archive_payloads(one, seq):
    """Large results archived to tool-archive/ (leases, manifest, retention
    pass, tool_outputs row, agent opportunity row)."""
    edited = str(SHARED["edited"])
    git_log = "".join(
        f"commit {i:040x}\nAuthor: Dev Person <dev{i % 7}@example.com>\nDate:   Mon Nov {1 + i % 28} 10:{i % 60:02d}:00 2026 +0100\n\n"
        f"    Fix module_{i} edge case when the cache is cold (#{1000 + i})\n\n" for i in range(120))
    py_source = "".join(f"def handler_{i}(event, context):\n    \"\"\"Handle event {i}.\"\"\"\n"
                        f"    return {{'status': 200, 'id': {i}}}\n\n" for i in range(150))
    secret_source = py_source + "AWS_KEY = 'AKIAIOSFODNN7EXAMPLE'\nTOKEN = 'ghp_" + "a" * 36 + "'\n"
    report = ("## Findings\n\n" + "".join(f"- `src/pkg_{i}/mod.py:{i * 3}`: the loop re-reads the config on every call; "
                                          f"hoist it out (saves ~{i}ms)\n" for i in range(160)) + "\n## Summary\n\nDone.\n")
    agent = {"tool_name": "Agent", "session_id": "eq-sess", "tool_use_id": "toolu_agent",
             "tool_input": {"description": "audit", "prompt": "find slow paths", "subagent_type": "Explore"},
             "tool_response": {"status": "completed", "content": [{"type": "text", "text": report}],
                               "totalDurationMs": 81234, "totalTokens": 52000}}

    def read(text, tuid="toolu_big", path=edited):
        return {"tool_name": "Read", "session_id": "eq-sess", "tool_use_id": tuid, "tool_input": {"file_path": path},
                "tool_response": {"type": "text", "file": {"filePath": path, "content": text,
                                                           "numLines": text.count("\n"), "startLine": 1,
                                                           "totalLines": text.count("\n")}}}

    def fresh_cleanup(home):
        (home / "snap").mkdir(parents=True, exist_ok=True)
        (home / "snap" / ".archive-cleanup.last").write_text("")

    def old_session(home):
        old = home / "snap" / "tool-archive" / "old-sess"
        old.mkdir(parents=True)
        (old / "toolu_old.json").write_text('{"response": "x"}')
        (old / "manifest.jsonl").write_text('{"tool_use_id": "toolu_old"}\n')
        stamp = time.time() - 3 * 86400
        for p in (old / "toolu_old.json", old / "manifest.jsonl", old):
            os.utime(p, (stamp, stamp))

    return [
        one("read python source 20k", read(py_source), "posttool-native"),
        one("read source with credentials", read(secret_source), "posttool-native"),
        one("read large, cleanup not due", read(py_source), "posttool-native", fresh_cleanup),
        one("read large, retention removes an old session", read(py_source), "posttool-native", old_session),
        one("read large, unsafe tool_use_id", read(py_source, tuid="toolu/../x y"), "posttool-native"),
        seq("read large twice (manifest grows)", [read(py_source), read(git_log, tuid="toolu_big2")],
            "posttool-native"),
        one("powershell git log", dict(bash_payload("git log -120", git_log), tool_name="PowerShell"),
            "posttool-native"),
        one("agent report 20k", agent, "posttool-native"),
        one("archive retention env", read(py_source), "posttool-native",
            env={"TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS": "0", "TOKEN_OPTIMIZER_ARCHIVE_CLEANUP_INTERVAL_SECONDS": "0"}),
        one("mcp json blob 40k", {"tool_name": "mcp__github__list_issues", "session_id": "eq-sess",
                                  "tool_use_id": "toolu_mj", "tool_input": {"repo": "x/y"},
                                  "tool_response": [{"type": "text", "text": json.dumps(
                                      [{"number": i, "title": f"Issue {i}", "state": "open", "labels": ["bug"],
                                        "body": "Steps to reproduce: " * 10} for i in range(120)])}]},
            "posttool-native"),
    ] + mcp_payloads(one, seq) + pipe_expand_payloads(one)


def pipe_expand_payloads(one):
    """Slices C and F: a `|` inside a quoted token (shlex punctuation
    re-tokenizing in _detect_pattern) and commands that mention `expand` but
    are not this installation's `measure.py expand` (recovery_output)."""
    hit = "src/module_{:04d}.py:42:    value = compute_something(arg_a, arg_b)\n"
    hits = "".join(hit.format(i) for i in range(460))
    return [
        one("bash rg with a quoted alternation", bash_payload('rg -n "compute|value" src', hits), "posttool-native"),
        one("bash grep with an escaped alternation", bash_payload("grep -rn 'compute_something\\|arg_a' src", hits),
            "posttool-native"),
        one("bash grep piped to head, no spaces", bash_payload("grep -rn compute src|head -400", hits),
            "posttool-native"),
        one("bash grep stderr pipe", bash_payload("grep -rn compute src |& head -400", hits), "posttool-native"),
        one("bash grep for the word expand", bash_payload("grep -rn expand src", hits), "posttool-native"),
        # `py` (an interpreter name recovery_output accepts) keeps these commands out of
        # MEASURE_RE, which would rewrite `python ...measure.py` to <measure> in the
        # fixture and change the thrash guard's command hash on replay.
        one("bash expand with a Git Bash style path", bash_payload("py /c/x/measure.py expand abc", hits),
            "posttool-native"),
        one("bash expand with a split word", bash_payload("py measure.py e'xpand' abc", hits), "posttool-native"),
        one("bash expand with an unknown path", bash_payload("py C:/nope/measure.py expand abc --lines 5", hits),
            "posttool-native"),
        one("powershell expand, relative script", dict(bash_payload("python measure.py expand abc", hits),
                                                      tool_name="PowerShell"), "posttool-native"),
    ]


def mcp_payloads(one, seq):
    """MCP results of 4096+ chars: archive with the re-fetch fingerprint,
    structured preview replacement (outline, json/paths/table/text types),
    savings and tripwire rows, built-in exemptions, live-state tools, and the
    tripwire demoting a tool whose replacements never paid off."""
    def mcp(tool, text, tuid="toolu_mc", tool_input=None, **extra):
        return dict({"tool_name": tool, "session_id": "eq-sess", "tool_use_id": tuid, "transcript_path": str(SHARED["transcript"]),
                     "tool_input": tool_input if tool_input is not None else {"q": "x"},
                     "tool_response": [{"type": "text", "text": text}]}, **extra)

    markdown = "# Guide\n\n" + "".join(f"## Section {i}\n\n" + "Body text for this section. " * 12 + "\n\n" for i in range(40))
    paths = "".join(f"/repo/src/pkg_{i % 9}/module_{i:03d}.py\n" for i in range(300))
    table = "| id | name | state |\n|----|------|-------|\n" + "".join(f"| {i} | item {i} | open |\n" for i in range(200))
    emoji = "start " + "family 👨‍👩‍👧 " * 600 + "end"

    def demoted(home):
        import sqlite3
        conn = sqlite3.connect(home / "snap" / "trends.db")
        conn.execute("CREATE TABLE mcp_archive_net_observations (tool TEXT NOT NULL, session TEXT NOT NULL, "
                     "archive_id TEXT NOT NULL, created REAL NOT NULL, saved INTEGER NOT NULL, PRIMARY KEY(session, archive_id))")
        conn.execute("CREATE TABLE savings_events (id INTEGER PRIMARY KEY AUTOINCREMENT, timestamp TEXT NOT NULL, "
                     "event_type TEXT NOT NULL, tokens_saved INTEGER NOT NULL DEFAULT 0, cost_saved_usd REAL NOT NULL "
                     "DEFAULT 0.0, session_id TEXT, detail TEXT)")
        old = time.time() - 3600
        conn.executemany("INSERT INTO mcp_archive_net_observations VALUES (?,?,?,?,?)",
                         [("mcp__srv__noisy", "eq-sess", f"toolu_o{i}", old - i, 0) for i in range(20)])
        conn.commit()
        conn.close()

    return [
        one("mcp markdown with outline", mcp("mcp__docs__read", markdown), "posttool-native"),
        one("mcp path list", mcp("mcp__fs__list", paths), "posttool-native"),
        one("mcp table", mcp("mcp__db__query", table), "posttool-native"),
        one("mcp emoji clusters at the cut", mcp("mcp__srv__echo", emoji), "posttool-native"),
        one("mcp exempt (context7 docs)", mcp("mcp__context7__query-docs", markdown), "posttool-native"),
        one("mcp live-state tool", mcp("mcp__claude-in-chrome__read_page", markdown), "posttool-native"),
        one("mcp no tool_input", dict(mcp("mcp__srv__tool", markdown), tool_input=None), "posttool-native"),
        seq("mcp same call twice (fingerprint, verify)", [mcp("mcp__srv__tool", table, "toolu_mc1"),
                                                          mcp("mcp__srv__tool", table, "toolu_mc2")], "posttool-native"),
        one("mcp tripwire demotes (shadow)", mcp("mcp__srv__noisy", markdown), "posttool-native", demoted),
        one("mcp tripwire demotes (active)", mcp("mcp__srv__noisy", markdown), "posttool-native", demoted,
            env={"TOKEN_OPTIMIZER_MCP_ARCHIVE_TRIPWIRE": "active"}),
        one("mcp exempt list configured goes to python", mcp("mcp__srv__tool", markdown), "fast",
            env={"TOKEN_OPTIMIZER_ARCHIVE_EXEMPT_TOOLS": "mcp__srv__*"}),
    ]


def dump_state(home):
    """Every SQLite table and every file under home, with what differs by
    nature masked: wall-clock values, random ids, the home path."""
    import re
    import sqlite3
    iso = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?([+-]\d\d:?\d\d)?")
    iso_space = re.compile(r"\d{4}-\d\d-\d\d \d\d:\d\d:\d\d")
    ts_cols ={"timestamp", "last_ts", "served_at", "cached_at", "last_access", "created"}
    state = {"files": [], "db": {}}
    _settle(home)
    for p in sorted(home.rglob("*")):
        rel = p.relative_to(home).as_posix()
        if rel.startswith(".cache") or p.is_dir() or rel.endswith(("-wal", "-shm", ".guard")):
            continue
        # session_store names a session id it cannot use fallback-<random hex>
        name = re.sub(r"fallback-[0-9a-f]{12}", "fallback-<id>", re.sub(r"[0-9a-f]{32}", "<id>", rel))
        # context_reset_marker.publish stripes its guard by sha256(marker path)[0] & 15:
        # the marker path holds the home dir, so the stripe differs per home
        name = re.sub(r"(\.context-reset-guard-)[0-9a-f]$", r"\1<n>", name)
        # checkpoint files: <sid>-<YYYYmmdd-HHMMSS>-u<16 random hex>[-trigger].md/.json
        name = re.sub(r"\d{8}-\d{6}-u[0-9a-f]{16}", "<ts>-u<id>", name)

        def at_home(text):
            return text.replace(json.dumps(str(home))[1:-1], "<home>").replace(str(home), "<home>")

        def clocks(text):
            # the transcript's st_ino differs per home
            text = re.sub(r'"inode": \d+', '"inode": 0', text)
            text = re.sub(r'"device": \d+', '"device": 0', text)  # st_dev: a volume serial, per machine
            # the git state of the repo the recorder runs in (HEAD changes with every commit)
            text = re.sub(r'"sha": "[^"]*"', '"sha": "<sha>"', text)
            text = re.sub(r'"branch": "[^"]*"', '"branch": "<branch>"', text)
            text = re.sub(r"Git: [^\s|]+", "Git: <git>", text)
            text = re.sub(r'"progressive_capture_ms": \d+', '"progressive_capture_ms": 0', text)
            text = re.sub(r'"(_nudge_last_epoch|_nudge_fire_epoch)": [0-9.eE+-]+', r'"\1": 0', text)
            # any other repr(time.time()) (_warn_last_epoch, the cache's own stamps): its length varies
            return re.sub(r'\b\d{10}\.\d+', "0.0", text)

        if p.suffix in (".lease", ".qlease"):
            state["files"].append((name, "<lease>"))  # holds a pid and a deadline
        elif p.name == "cohort_tripwire.json":
            # `_cached_ts` is repr(time.time()): its length varies run to run
            text = re.sub(r'"_cached_ts": [0-9.eE+-]+', '"_cached_ts": 0', p.read_bytes().decode("utf-8"))
            state["files"].append((name, len(text.encode("utf-8"))))
        elif "token-optimizer/checkpoints/" in rel and p.suffix in (".md", ".json"):
            # checkpoints byte for byte (CRLF folded) with the clocks and the home masked
            text = iso.sub("<iso>", at_home(p.read_bytes().decode("utf-8").replace("\r\n", "\n")))
            state["files"].append((name, clocks(text)))
        elif p.name.startswith("quality-cache-") and p.suffix == ".json":
            # its size, with the elapsed milliseconds of a progressive capture, the epochs
            # of a nudge (repr(time.time()) varies in length) and the home masked
            state["files"].append((name, len(clocks(at_home(p.read_bytes().decode("utf-8"))).encode("utf-8"))))
        elif "tool-archive/" in rel and p.suffix in (".json", ".jsonl"):
            # archived results and manifests byte for byte (newlines included)
            state["files"].append((name, iso.sub("<iso>", p.read_bytes().decode("utf-8"))))
        elif p.name == "context_reset_at":
            # repr(time.time()): its length varies run to run (trailing digits)
            state["files"].append((name, "<ts>"))
        elif p.suffix == ".json" and "redact-patterns-status" in p.name:
            text = iso.sub("<iso>", p.read_text(encoding="utf-8").replace(json.dumps(str(home))[1:-1], "<home>"))
            state["files"].append((name, text))
        elif p.suffix != ".db":
            state["files"].append((name, p.stat().st_size))
    for db in sorted(home.rglob("*.db")):
        conn, copy_dir = _dump_connect(db)
        try:
            tables = conn.execute("SELECT name, sql FROM sqlite_master WHERE type IN ('table', 'index', 'trigger')"
                                  " ORDER BY name").fetchall()
            out = {"journal_mode": conn.execute("PRAGMA journal_mode").fetchone()[0], "schema": [], "rows": {}}
            for name, sql in tables:
                shadow = name.startswith("tool_outputs_fts_")  # FTS5 internals vary by SQLite version
                out["schema"].append((name, None if shadow else sql))
                if shadow or not sql or not sql.upper().startswith("CREATE TABLE"):
                    continue
                if name == "sqlite_sequence":
                    continue  # derived from the ids, and shifted by the skipped-for-budget rows below
                try:
                    cur = conn.execute(f'SELECT * FROM "{name}" ORDER BY rowid')
                except sqlite3.OperationalError:  # WITHOUT ROWID: primary-key order
                    cur = conn.execute(f'SELECT * FROM "{name}"')
                cols = [d[0] for d in cur.description]
                rows = []
                for row in cur.fetchall():
                    rec = dict(zip(cols, row))
                    # A handler that ran past its time budget logs an opportunity
                    # row; whether it does depends on the machine's speed, not on
                    # the logic under test (run.py overruns on slow runners, toidx
                    # does not), so neither side's such rows are compared.
                    if (name == "compression_events" and rec.get("feature") == "bash_compress_skipped"
                            and '"reason": "hook_budget"' in (rec.get("detail") or "")):
                        continue
                    vals = []
                    for col, v in zip(cols, row):
                        if col in ts_cols and v is not None:
                            v = "<ts>"
                        elif isinstance(v, str):
                            # also `YYYY-MM-DD HH:MM:SS`: a trends.db seeded by a subprocess in each home's setup
                            v = iso_space.sub("<iso>", iso.sub("<iso>", v))
                        vals.append(v)
                    rows.append(tuple(vals))
                out["rows"][name] = rows
            state["db"][re.sub(r"fallback-[0-9a-f]{12}", "fallback-<id>", db.relative_to(home).as_posix())] = out
        finally:
            conn.close()
            if copy_dir is not None:
                shutil.rmtree(copy_dir, ignore_errors=True)
    return state


def _settle(home, timeout=3.0):
    """Wait for SQLite work a hook process may still be finishing (a hot
    rollback journal under home) before the state is read."""
    stop = time.time() + timeout
    while time.time() < stop and any(home.rglob("*-journal")):
        time.sleep(0.05)


def _dump_connect(db):
    """A read-only connection that can read db now: retried while another
    process holds it mid-write (a read-only open cannot run recovery), else a
    read-write copy of the database and its journal/WAL files, where recovery
    runs on the copy. Returns (conn, copy_dir or None)."""
    import sqlite3
    for _attempt in range(40):
        conn = sqlite3.connect(db.resolve().as_uri() + "?mode=ro", uri=True)
        try:
            conn.execute("SELECT count(*) FROM sqlite_master").fetchone()
            return conn, None
        except sqlite3.OperationalError:
            conn.close()
            time.sleep(0.05)
    copy_dir = Path(tempfile.mkdtemp())
    for suffix in ("", "-wal", "-journal"):
        src = Path(str(db) + suffix)
        if src.exists():
            shutil.copy2(src, copy_dir / (db.name + suffix))
    return sqlite3.connect(copy_dir / db.name), copy_dir


WORK_MTIME_NS = 1_700_000_000 * 10**9  # fixed, so rows that record a file's mtime replay anywhere


def shared_work(base):
    """The files scenarios point at (SHARED), under base/work."""
    work = base / "work"
    work.mkdir(exist_ok=True)
    (work / "edited.py").write_text("x = 1\n", encoding="utf-8")
    (work / "big.py").write_text("".join(f"value_{i} = {i}  # padding padding padding\n" for i in range(1500)),
                                 encoding="utf-8")
    transcript = work / "transcript.jsonl"
    transcript.write_text(json.dumps({"message": {"content": [{"type": "tool_result", "tool_use_id": "toolu_eq_gfull",
                                                               "content": builtin_grep_content()}]}}) + "\n",
                          encoding="utf-8")
    compacted = work / "compacted.jsonl"
    compacted.write_text('{"type": "user"}\n{"type": "system", "subtype": "compact_boundary", "uuid": "b1"}\n',
                         encoding="utf-8")
    for p in work.iterdir():
        os.utime(p, ns=(WORK_MTIME_NS, WORK_MTIME_NS))
    SHARED.update(edited=work / "edited.py", missing=work / "missing.py", big=work / "big.py", transcript=transcript,
                  compacted=compacted, scripts=base / "plugin" / "skills" / "token-optimizer" / "scripts")
    return work


# ---- golden fixtures (--record) ---------------------------------------------------
# Every posttool scenario, run through run.py only, written as data the Go test
# TestPostToolGolden replays in-process: payloads, env, the expected toidx path,
# exit codes, stdout and dump_state, plus the home state after setup. Absolute
# paths become placeholders: <name> (as is), <name:json> (JSON-escaped),
# <name:fwd> (forward slashes) for name in home, work, plugin; the printed
# `measure.py expand` command becomes <measure>; stdout newlines are LF.

FIXTURE_DIR = REPO / "native" / "toidx" / "testdata" / "posttool"
MEASURE_RE = re.compile(r"""python3? (?:"[^"]*measure\.py"|'[^']*measure\.py'|[^\s"']*measure\.py)""")


def fx_variants(path):
    """Most escaped first: a JSON string inside JSON (the archived Read
    response: <name:json2>) holds the :json form as a substring otherwise."""
    s = str(path)
    j1 = json.dumps(s)[1:-1]
    j2 = json.dumps(j1)[1:-1]
    j3 = json.dumps(j2)[1:-1]
    return [(j3, ":json3"), (j2, ":json2"), (j1, ":json"), (s, ""), (Path(s).as_posix(), ":fwd")]


def fx_mask(text, roots):
    text = MEASURE_RE.sub("<measure>", text)
    for name, path in roots.items():
        for variant, suffix in fx_variants(path):
            text = text.replace(variant, f"<{name}{suffix}>")
    return text


def fx_mask_tree(value, roots):
    if isinstance(value, str):
        return fx_mask(value, roots)
    if isinstance(value, (list, tuple)):
        return [fx_mask_tree(v, roots) for v in value]
    if isinstance(value, dict):
        return {k: fx_mask_tree(v, roots) for k, v in value.items()}
    if isinstance(value, bytes):
        return {"b64": base64.b64encode(value).decode("ascii")}
    return value


def fx_bytes(data, roots):
    """Text (masked) when it decodes as UTF-8, else base64 verbatim."""
    try:
        return {"text": fx_mask(data.decode("utf-8"), roots)}
    except UnicodeDecodeError:
        return {"b64": base64.b64encode(data).decode("ascii")}


# A REAL literal in a dump (iterdump writes e.g. 1.796017987139225245e+09).
FX_REAL_RE = re.compile(r"(?<![\w.'\"])-?\d+\.\d+(?:[eE][+-]?\d+)?(?![\w.])")
FX_REL_WINDOW = 400 * 86400  # setup clocks: up to 400 days back, 1 day ahead
# A wall-clock datetime a setup wrote as text (token_optimizer_meta's backfill stamps come from
# _init_trends_db): it differs every recording, and nothing reads its value.
FX_WALL_RE = re.compile(r"(INSERT INTO \"token_optimizer_meta\" VALUES\('[^']*',')\d{4}-\d\d-\d\d \d\d:\d\d:\d\d(')")


def fx_rel_times(sql, now):
    """Epoch seconds a setup derived from time.time() (seeded rows' created
    columns) become <now-SECONDS> / <now+SECONDS>, whole seconds (the few ms
    between seeding and this snapshot would otherwise differ per recording),
    so a fixture records the age the logic under test sees, not the
    recording's clock; TestPostToolGolden substitutes the replay's now."""
    def rel(m):
        v = float(m.group(0))
        if not now - FX_REL_WINDOW <= v <= now + 86400:
            return m.group(0)
        off = round(now - v)
        return f"<now-{off}>" if off >= 0 else f"<now+{-off}>"
    return FX_REAL_RE.sub(rel, sql)


def fx_snapshot(home, roots, now):
    """The home after setup as replayable entries (files verbatim, SQLite as SQL)."""
    import sqlite3
    entries = []
    for p in sorted(home.rglob("*"), key=lambda q: q.relative_to(home).as_posix()):
        rel = p.relative_to(home).as_posix()
        if rel.startswith(".cache"):
            continue
        age = now - p.stat().st_mtime
        entry = {"path": rel, "age": round(age) if age >= 60 else 0}
        if p.is_dir():
            entry["kind"] = "dir"
        elif p.suffix == ".db":
            conn = sqlite3.connect(p)
            try:
                entry.update(kind="db", journal_mode=conn.execute("PRAGMA journal_mode").fetchone()[0],
                             sql=FX_WALL_RE.sub(r"\g<1>2000-01-01 00:00:00\g<2>",
                                                fx_rel_times(fx_mask("\n".join(conn.iterdump()), roots), now)))
            finally:
                conn.close()
        else:
            entry.update(kind="file", **fx_bytes(p.read_bytes(), roots))
        entries.append(entry)
    return entries


GOLDEN_LEN = 120        # len(str(base)) on every machine (headroom under Windows' 260-char MAX_PATH)
GOLDEN_ESC_EXTRA = 20   # json.dumps(str(base)) is this much longer on Windows (escaped backslashes)
GOLDEN_MARKER = ".toidx-golden-base"
GOLDEN_CHILDREN = ("plugin", "work", "home")
GOLDEN_SAFE_CHARS = re.compile(r"^[A-Za-z0-9_.:/\\-]+$")


def golden_base():
    """The directory fixtures are recorded and replayed under: inside the repo
    (native/toidx/testdata/.golden-run, gitignored; TOIDX_GOLDEN_BASE names
    another parent), padded so its length -- and on Windows its JSON-escaped
    length -- is the same on every machine. Path-derived lengths (archived
    text, pointers, savings counts) then replay although the bytes differ.
    TestPostToolGolden builds the same base."""
    parent = Path(os.environ.get("TOIDX_GOLDEN_BASE") or (REPO / "native" / "toidx" / "testdata" / ".golden-run"))
    parent = parent.resolve() / ".golden-run" if os.environ.get("TOIDX_GOLDEN_BASE") else parent.resolve()
    prefix = str(parent) + os.sep + "b"
    if not GOLDEN_SAFE_CHARS.match(prefix):
        raise SystemExit(f"golden base: {prefix!r} holds characters that quoting or escaping would change; "
                         "set TOIDX_GOLDEN_BASE to a plain ASCII directory")
    nested = 0
    if os.sep == "\\":
        nested = GOLDEN_ESC_EXTRA - prefix.count("\\")  # each \a level adds one escaped backslash
        if nested < 0:
            raise SystemExit(f"golden base: {prefix!r} is nested too deeply (more than {GOLDEN_ESC_EXTRA} levels)")
    fill = GOLDEN_LEN - len(prefix) - 2 * nested
    if fill < 0:
        raise SystemExit(f"golden base: {prefix!r} is longer than {GOLDEN_LEN} characters; "
                         "set TOIDX_GOLDEN_BASE to a shorter directory")
    base = Path(prefix + "x" * fill + (os.sep + "a") * nested)
    assert len(str(base)) == GOLDEN_LEN
    return parent, base


def golden_prepare():
    """Create the base (with its marker) and empty its known children. Never
    deletes the base itself or anything outside it."""
    parent, base = golden_base()
    rel = str(base)[len(str(parent)) + 1:]
    if not re.fullmatch(r"bx*(?:[\\/]a)*", rel) or parent.name != ".golden-run":
        raise SystemExit(f"golden base: refusing {base}")
    base.mkdir(parents=True, exist_ok=True)
    marker = base / GOLDEN_MARKER
    if not marker.is_file():
        if any(p.name not in GOLDEN_CHILDREN for p in base.iterdir()):
            raise SystemExit(f"golden base: {base} holds files the harness did not create")
        marker.write_text("created by native/tests/hook_equivalence.py\n", encoding="utf-8")
    for child in GOLDEN_CHILDREN:
        golden_rmchild(base, child)
    return base


def golden_rmchild(base, name):
    if name not in GOLDEN_CHILDREN or not (base / GOLDEN_MARKER).is_file():
        raise SystemExit(f"golden base: refusing to delete {base / name}")
    target = base / name
    if target.is_symlink():
        target.unlink()
        return
    # A hook can leave a detached child behind (the dashboard self-heal, the
    # recommendations refresh, the code-map warm): it runs for seconds after
    # the hook returned and holds files under the base, so Windows refuses the
    # delete. Retry, and from the second try stop whatever still runs from the
    # base (it is a scratch directory the harness owns).
    tries = 9
    for attempt in range(tries):
        if not target.exists():
            return
        try:
            shutil.rmtree(target)
            return
        except OSError:
            if attempt == tries - 1:
                raise
            if attempt >= 1:
                golden_reap(base)
            time.sleep(0.5 * (attempt + 1))


def golden_reap(base):
    """Stop the processes whose command line names the golden base (detached
    hook children). Windows only: the other platforms release deleted files."""
    if os.name != "nt":
        return
    needle = str(base).replace("'", "''")
    script = ("Get-CimInstance Win32_Process | Where-Object { $_.ProcessId -ne $PID -and $_.ProcessId -ne %d "
              "-and $_.CommandLine -and $_.CommandLine.IndexOf('%s', [StringComparison]::OrdinalIgnoreCase) -ge 0 } "
              "| ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }"
              % (os.getpid(), needle))
    try:
        subprocess.run(["powershell", "-NoProfile", "-NonInteractive", "-Command", script],
                       capture_output=True, timeout=60, check=False)
    except (OSError, subprocess.SubprocessError):
        pass


def golden_hash_masks(work):
    """sha256 hex digests of the work paths a scenario can hash (an edit's
    checkpoint_edit:<sha256(path)> row) -> placeholders."""
    names = sorted({p.name for p in work.iterdir()} | {"missing.py"})
    out = {}
    for n in names:
        p = work / n
        for variant, suffix in fx_variants(p):
            out[hashlib.sha256(variant.encode("utf-8")).hexdigest()] = f"<sha256:work{suffix}/{n}>"
    return out


def golden_mask_hashes(value, masks):
    if isinstance(value, str):
        for digest, ph in masks.items():
            value = value.replace(digest, ph)
        return value
    if isinstance(value, list):
        return [golden_mask_hashes(v, masks) for v in value]
    if isinstance(value, dict):
        return {k: golden_mask_hashes(v, masks) for k, v in value.items()}
    return value


def golden_mask_columns(state, home):
    """Columns whose value hashes text that holds a path (tool_outputs.output_hash
    = sha256 of the response head) become <hash>."""
    import sqlite3
    for rel, out in state["db"].items():
        rows = out["rows"].get("tool_outputs")
        db = home / rel
        if not rows or not db.exists():
            continue
        conn = sqlite3.connect(db.resolve().as_uri() + "?mode=ro", uri=True)
        try:
            cols = [r[1] for r in conn.execute("PRAGMA table_info(tool_outputs)").fetchall()]
        finally:
            conn.close()
        if "output_hash" in cols:
            i = cols.index("output_hash")
            out["rows"]["tool_outputs"] = [[*r[:i], "<hash>" if r[i] is not None else None, *r[i + 1:]] for r in rows]


def record_fixtures(outdir):
    base = golden_prepare()
    root = build_root(base)
    clean = {k: v for k, v in os.environ.items() if not k.startswith(("TOKEN_OPTIMIZER", "CLAUDE", "PYTHON"))}
    clean.update(TOKEN_OPTIMIZER_NO_PROC_SCAN="1")
    work = shared_work(base)
    hash_masks = golden_hash_masks(work)
    outdir.mkdir(parents=True, exist_ok=True)
    for old in outdir.glob("*.json"):
        old.unlink()
    (outdir / "_work.json").write_bytes((json.dumps(
        {"mtime_ns": WORK_MTIME_NS,
         "files": {p.name: fx_bytes(p.read_bytes(), {}) for p in sorted(work.iterdir())}}, indent=1) + "\n").encode())
    slugs = set()
    for idx, (name, stdins, setup, expected, extra) in enumerate(posttool_payloads()):
        home = base / "home"
        roots = {"home": home, "work": work, "plugin": root}
        previous = None  # the last try's result when only handlers overran
        for attempt in range(1, 6):
            golden_rmchild(base, "home")
            (home / "snap").mkdir(parents=True)
            env = dict(clean, USERPROFILE=str(home), HOME=str(home), TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"),
                       CLAUDE_PLUGIN_ROOT=str(root), **(extra or {}))
            if setup:
                setup(home)
            pre = fx_snapshot(home, roots, time.time())
            codes, outs, notices = [], [], []
            for stdin in stdins:
                proc = subprocess.run([sys.executable, str(root / "hooks" / "run.py"), POSTTOOL],
                                      input=expand_home(stdin, home), capture_output=True, env=env, timeout=120)
                codes.append(proc.returncode)
                outs.append(fx_bytes(proc.stdout.replace(b"\r\n", b"\n"), roots))
                notices += budget_notices(proc.stderr)
            state = dump_state(home)
            golden_mask_columns(state, home)
            state = golden_mask_hashes(fx_mask_tree(state, roots), hash_masks)
            state["files"] = sorted(state["files"])
            state["db"] = dict(sorted(state["db"].items()))
            if not notices:
                break
            # A handler that only overran ("...; continuing") still finished its
            # work; its hook_budget row is filtered by dump_state. Two such tries
            # in a row with the same result are a golden (a slow runner); the
            # runner deadline or a skipped handler never is.
            result = (pre, codes, outs, state)
            only_overran = all(n.endswith("; continuing") for n in notices)
            if only_overran and previous == result:
                print(f"accept {name}: handler overruns only, same result in tries {attempt - 1} and {attempt}")
                break
            previous = result if only_overran else None
            print(f"retry {name} (try {attempt}): " + " | ".join(notices))
        else:
            raise SystemExit(f"recording {name}: a runner budget notice in 5 tries")
        slug = re.sub(r"[^a-z0-9]+", "-", name.lower()).strip("-")
        while slug in slugs:
            slug += "-x"
        slugs.add(slug)
        fixture = {"name": name, "golden_base": 2, "expected_path": expected, "env": extra or {},
                   "payloads": [fx_bytes(expand_home(s, home), roots) for s in stdins], "pre": pre,
                   "codes": codes, "stdouts": outs, "state": state}
        text = json.dumps(fixture, indent=1, ensure_ascii=False)
        # Recorded on Windows with paths, CRLF text files or backslashes: the
        # Go replay needs Windows semantics for those.
        fixture["windows_only"] = sys.platform == "win32" and any(
            mark in text for mark in ("<work", "<home", "<plugin", "<measure>", "\\r\\n", "\\\\"))
        (outdir / f"{slug}.json").write_bytes((json.dumps(fixture, indent=1, ensure_ascii=False) + "\n").encode())
        print(f"recorded {slug}: path={expected}")
    for child in GOLDEN_CHILDREN:
        golden_rmchild(base, child)
    return 0


def check_fixtures(committed, fresh=None):
    """Compare fixtures recorded now (into fresh, or a temp dir) with the
    committed ones, parsed so newline styles do not matter; non-zero when any
    is stale."""
    if fresh is None:
        fresh = Path(tempfile.mkdtemp()).resolve() / "posttool"
        record_fixtures(fresh)
    names = sorted({p.name for p in committed.glob("*.json")} | {p.name for p in fresh.glob("*.json")})
    stale = []
    for n in names:
        a, b = committed / n, fresh / n
        if not a.exists() or not b.exists() or json.loads(a.read_bytes()) != json.loads(b.read_bytes()):
            stale.append(n)
    for n in stale:
        print(f"STALE {n}")
    print("fixtures up to date" if not stale else
          f"{len(stale)} stale fixture(s): regenerate with python native/tests/hook_equivalence.py --record {committed}")
    return 1 if stale else 0


def _clip(value, limit=1500):
    text = repr(value)
    return text if len(text) <= limit else f"{text[:limit]}... <{len(text) - limit} more chars>"


def show_state_diff(a, b):
    """Print every field where the (exit codes, stdouts, state) results of
    run.py (a) and toidx (b) differ, each value clipped so a huge one cannot
    swallow the log; the whole results (clipped) when no field explains it."""
    shown = 0

    def show(label, x, y):
        nonlocal shown
        shown += 1
        print(f"   {label}:\n     run.py={_clip(x)}\n     toidx ={_clip(y)}")

    if len(a) != len(b) or len(a) != 3:
        show("result shape", a, b)
        return
    for i, (x, y) in enumerate(zip(a[0], b[0])):
        if x != y:
            show(f"exit code of call {i + 1}", x, y)
    for i, (x, y) in enumerate(zip(a[1], b[1])):
        if x != y:
            show(f"stdout of call {i + 1}", x, y)
    if len(a[0]) != len(b[0]) or len(a[1]) != len(b[1]):
        show("call counts", (len(a[0]), len(a[1])), (len(b[0]), len(b[1])))
    sa, sb = a[2], b[2]
    for key in sorted(set(sa) | set(sb)):
        x, y = sa.get(key), sb.get(key)
        if x == y:
            continue
        if key == "files" and isinstance(x, list) and isinstance(y, list):
            only_a = [f for f in x if f not in y]
            only_b = [f for f in y if f not in x]
            show("files (only on that side)", only_a, only_b)
            by_b = {f[0]: f[1] for f in only_b}
            for name, va in ((f[0], f[1]) for f in only_a):
                vb = by_b.get(name)
                if isinstance(va, str) and isinstance(vb, str):
                    at = next((k for k in range(min(len(va), len(vb))) if va[k] != vb[k]), min(len(va), len(vb)))
                    print(f"   first difference in {name} at char {at}:\n     run.py={va[max(0, at - 200):at + 300]!r}"
                          f"\n     toidx ={vb[max(0, at - 200):at + 300]!r}")
            if not only_a and not only_b:
                show("files (order or duplicates)", x, y)
        elif key == "db" and isinstance(x, dict) and isinstance(y, dict):
            for db in sorted(set(x) | set(y)):
                dx, dy = x.get(db), y.get(db)
                if dx == dy:
                    continue
                if not isinstance(dx, dict) or not isinstance(dy, dict):
                    show(f"db {db}", dx, dy)
                    continue
                for part in sorted(set(dx) | set(dy)):
                    px, py = dx.get(part), dy.get(part)
                    if px == py:
                        continue
                    if part == "rows" and isinstance(px, dict) and isinstance(py, dict):
                        for table in sorted(set(px) | set(py)):
                            if px.get(table) != py.get(table):
                                show(f"db {db} table {table}", px.get(table), py.get(table))
                    else:
                        show(f"db {db} {part}", px, py)
        else:
            show(f"state {key}", x, y)
    if not shown:
        show("results (no field-level difference found)", a, b)


def posttool_checks(toidx, base, root, clean, out, trace):
    """PostToolUse through run.py and through toidx: same exit code and stdout
    (with the home path masked), and the path toidx took. Each run gets its own
    home, so session state from the first run cannot change the second."""
    failures = 0
    counter = [0]

    def env_for(setup):
        counter[0] += 1
        home = base / f"post-home-{counter[0]}"
        (home / "snap").mkdir(parents=True)
        env = dict(clean, USERPROFILE=str(home), HOME=str(home), TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"))
        record(home, env)
        if setup:
            setup(home)
        return home, env

    def mask(data, home):
        for s in (str(home), json.dumps(str(home))[1:-1]):
            data = data.replace(s.encode(), b"<home>")
        return data

    def both(plugin, stdin, setup, extra=None):
        results = []
        for cmd in ([sys.executable, str(plugin / "hooks" / "run.py"), POSTTOOL],
                    [str(toidx), "hook", str(plugin / "hooks" / "run.py"), POSTTOOL]):
            home, env = env_for(setup)
            env.update(CLAUDE_PLUGIN_ROOT=str(plugin), **(extra or {}))
            if trace.exists():
                trace.unlink()
            code, stdout, seen = run(cmd, env, out, stdin)
            results.append((code, mask(stdout, home), seen))
        taken = trace.read_text().strip() if trace.exists() else "?"
        return results[0], results[1], taken

    def both_seq(plugin, payloads, setup, extra=None):
        """Each path runs every payload in order in its own fresh home; returns
        (exit codes, stdouts, state) per path and the path toidx took last."""
        results = []
        taken = "?"
        cut = []  # per path: the runner deadline fired on one of its runs
        for cmd in ([sys.executable, str(plugin / "hooks" / "run.py"), POSTTOOL],
                    [str(toidx), "hook", str(plugin / "hooks" / "run.py"), POSTTOOL]):
            home, env = env_for(setup)
            env.update(CLAUDE_PLUGIN_ROOT=str(plugin), **(extra or {}))
            codes, outs, errs = [], [], []
            for stdin in payloads:
                if trace.exists():
                    trace.unlink()
                code, stdout, _seen = run(cmd, env, out, expand_home(stdin, home), errs)
                codes.append(code)
                outs.append(mask(stdout, home))
                taken = trace.read_text().strip() if trace.exists() else "?"
            cut.append(any(timing_cut(e) for e in errs))
            results.append((codes, outs, dump_state(home)))
        return results[0], results[1], taken, cut

    shared_work(base)
    payloads = posttool_payloads()
    # Warm the bytecode of the real runner and its handlers once.
    both(root, payloads[7][1][0], None)
    slow = []
    for name, stdins, setup, expected, extra in payloads:
        # A second try absorbs a slow CI spawn. Runs with a runner budget
        # notice on either side (the deadline cut the run short, toidx's
        # trace then staying "fast"; or a handler overran and its skip row
        # shifted later ids) are not comparable: retried up to 5 times, then
        # reported as SLOW instead of DIFF.
        attempt = 0
        while True:
            attempt += 1
            a, b, taken, cut = both_seq(root, stdins, setup, extra)
            same = a == b and taken == expected
            if same or attempt >= (5 if any(cut) else 2):
                break
        if not same and any(cut):
            slow.append(name)
            print(f"SLOW posttool {name}: a runner budget notice in the last of {attempt} tries"
                  f" (run.py={cut[0]} toidx={cut[1]}); not compared")
            print(f"::warning::hook_equivalence: posttool {name} hit a runner budget {attempt} times")
            continue
        failures += not same
        print(f"{'ok  ' if same else 'DIFF'} posttool {name}: path={taken} stdout={sum(len(o) for o in a[1])}B")
        if not same:
            print("   expected path:", expected)
            show_state_diff(a, b)
    if len(slow) > 3:  # a few are CI disk noise; many would hide a real slowdown
        failures += 1
        print(f"DIFF posttool: {len(slow)} scenarios hit a runner budget: {slow}")

    # Stdin reaches the handler byte for byte, small or streamed past the 1 MiB
    # decision cap (a probe stands in for the runner, so toidx never answers).
    probe_root = build_root(base / "probe-root")
    (probe_root / "hooks" / "posttooluse_runner.py").write_text(POST_PROBE, encoding="utf-8")
    big = json.dumps({"tool_name": "Bash", "tool_response": {"stdout": "zé\r\n" * 600_000}},
                     ensure_ascii=False).encode("utf-8")
    for name, stdin, extra in (("probe: small", b'{"tool_name": "Bash"}', None),
                               ("probe: no-op shape", b"{}", None),
                               ("probe: empty", b"", None),
                               ("probe: 4 MB", big, None),
                               ("probe: switch off", b"{}", {"TOKEN_OPTIMIZER_NATIVE_POSTTOOL": "0"})):
        a, b, taken = both(probe_root, stdin, None, extra)
        same = a == b and a[2] is not None and a[2]["len"] == len(stdin) and taken == "fast"
        failures += not same
        print(f"{'ok  ' if same else 'DIFF'} posttool {name}: path={taken}")
        if not same:
            print("   run.py:", a)
            print("   toidx :", b)
    return failures


def main():
    # Line by line: a crash must not take the buffered report with it.
    sys.stdout.reconfigure(line_buffering=True)
    if len(sys.argv) >= 3 and sys.argv[1] == "--record":
        return record_fixtures(Path(sys.argv[2]).resolve())
    if len(sys.argv) >= 3 and sys.argv[1] == "--check":
        return check_fixtures(Path(sys.argv[2]).resolve(), Path(sys.argv[3]).resolve() if len(sys.argv) > 3 else None)
    toidx = Path(sys.argv[1]).resolve()
    # resolve(): long form, since runners put TEMP under an 8.3 short name and
    # toidx defers to run.py (medium path) for any path that resolving changes.
    base = Path(tempfile.mkdtemp()).resolve()
    root = build_root(base)
    home = base / "home"
    (home / ".claude" / "token-optimizer").mkdir(parents=True)
    cfg = home / ".claude" / "token-optimizer" / "config.json"
    settings = home / ".claude" / "settings.json"
    out = base / "probe.json"
    clean = {k: v for k, v in os.environ.items()
             if not k.startswith(("TOKEN_OPTIMIZER", "CLAUDE", "PYTHON"))}
    trace = base / "trace.txt"
    clean.update(USERPROFILE=str(home), HOME=str(home), CLAUDE_PLUGIN_ROOT=str(root), PROBE_OUT=str(out),
                 TOKEN_OPTIMIZER_NO_PROC_SCAN="1", TOIDX_HOOK_TRACE=str(trace))
    record(home, clean)

    # (name, setup, args, path toidx must take)
    scenarios = [
        ("no config", lambda: None, ["hooks/probe_runner.py", "a", "b"], "fast"),
        ("consent given", lambda: cfg.write_text('{"enterprise_consent_shown": true}'), ["hooks/probe_runner.py"], "fast"),
        ("opted out", lambda: cfg.write_text('{"enterprise_consent_shown": false, "v5_welcome_shown": false}'),
         ["hooks/probe_runner.py"], "exit"),
        ("opted out, exempt arg", None, ["hooks/probe_runner.py", "consent"], "fast"),
        ("backfill", lambda: cfg.write_text('{"v5_welcome_shown": true}'), ["hooks/probe_runner.py"], "medium"),
        ("disabled", lambda: settings.write_text(
            '{"enabledPlugins": {"token-optimizer@token-optimizer-native-mixed": false}}'), ["hooks/probe_runner.py"], "exit"),
        ("enabled again", lambda: settings.write_text('{"enabledPlugins": {}}'), ["hooks/probe_runner.py"], "fast"),
        ("session-end-flush", None, ["hooks/probe_runner.py", "session-end-flush"], "fast"),
        ("missing target", None, ["hooks/nope.py"], "exit"),
        ("traversal", None, ["../x.py"], "exit"),
        ("git work tree", lambda: (base / ".git").mkdir(), ["hooks/probe_runner.py"], "fast"),
    ]
    failures = 0
    for name, setup, args, expected_path in scenarios:
        if setup:
            setup()
        if name == "backfill":
            # run.py rewrites the config; restore it between the two runs.
            a = run([sys.executable, str(root / "hooks" / "run.py"), *args], clean, out)
            cfg.write_text('{"v5_welcome_shown": true}')
        else:
            a = run([sys.executable, str(root / "hooks" / "run.py"), *args], clean, out)
        b = run([str(toidx), "hook", str(root / "hooks" / "run.py"), *args], clean, out)
        taken = trace.read_text().strip() if trace.exists() else "?"
        if trace.exists():
            trace.unlink()
        same = a == b and taken == expected_path
        failures += not same
        print(f"{'ok  ' if same else 'DIFF'} {name}: ran={a[2] is not None} path={taken}")
        if not same:
            print("   expected path:", expected_path)
            print("   run.py:", a)
            print("   toidx :", b)
    # stale CLAUDE_PLUGIN_ROOT
    stale = dict(clean, CLAUDE_PLUGIN_ROOT=str(root / "gone"))
    a = run([sys.executable, str(root / "hooks" / "run.py"), "hooks/probe_runner.py"], stale, out)
    b = run([str(toidx), "hook", str(root / "hooks" / "run.py"), "hooks/probe_runner.py"], stale, out)
    print(f"{'ok  ' if a == b else 'DIFF'} stale plugin root")
    failures += a != b
    # no interpreter record -> 75, nothing run
    norec = dict(clean, PATH=clean.get("PATH", "") + ";C:\\no-record")
    code, _, seen = run([str(toidx), "hook", str(root / "hooks" / "run.py"), "hooks/probe_runner.py"], norec, out)
    print(f"{'ok  ' if code == 75 and seen is None else 'DIFF'} no record -> 75")
    failures += not (code == 75 and seen is None)
    failures += posttool_checks(toidx, base, root, clean, out, trace)
    print("OK" if not failures else f"FAILED ({failures})")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
