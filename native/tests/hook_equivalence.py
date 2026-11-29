"""Check `toidx hook` against hooks/run.py (Windows; run by CI).

Builds a throwaway plugin root (the real hooks/, skills/ scripts and
manifests, plus a probe runner that records its argv and environment), then
runs each scenario twice, through `python hooks/run.py` and through
`toidx hook`, and compares what the probe saw (or that it did not run).

    python native/tests/hook_equivalence.py path/to/toidx.exe
"""
import hashlib
import json
import os
import shutil
import subprocess
import sys
import tempfile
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


def run(cmd, env, out, stdin=b"payload"):
    if out.exists():
        out.unlink()
    proc = subprocess.run(cmd, input=stdin, capture_output=True, env=env, timeout=120)
    seen = json.loads(out.read_text(encoding="utf-8")) if out.exists() else None
    if seen and seen.get("env", {}).get("TOKEN_OPTIMIZER_HOOK_PARENT_PID"):
        seen["env"]["TOKEN_OPTIMIZER_HOOK_PARENT_PID"] = "<pid>"  # differs by construction
    return proc.returncode, proc.stdout, seen


def posttool_payloads():
    """(name, stdin bytes, setup(home) or None, path toidx must take) for the real runner."""
    line = "src/module_{:04d}.py:42:    value = compute_something(arg_a, arg_b)\n"
    grep_30k = "".join(line.format(i) for i in range(460))

    def js(obj):
        return json.dumps(obj).encode()

    def fresh_cache(home):
        (home / "snap" / "quality-cache-eq-sess.json").write_text("{}")

    bash = {"tool_name": "Bash", "tool_input": {"command": "grep -rn compute_something src"},
            "tool_response": {"stdout": grep_30k, "stderr": "", "exit_code": 0}, "session_id": "eq-sess"}
    return [
        ("empty stdin", b"", None, "posttool"),
        ("unmatched tool", js({"tool_name": "WebFetch", "session_id": "eq-sess"}), None, "posttool"),
        ("unmatched tool, fresh quality cache", js({"tool_name": "WebFetch", "session_id": "eq-sess"}),
         fresh_cache, "posttool"),
        ("failure without exit code", js({"hook_event_name": "PostToolUseFailure", "tool_name": "Bash",
                                          "error": "Command timed out", "tool_input": {"command": "sleep 9"},
                                          "session_id": "eq-sess"}), None, "posttool"),
        ("failure with exit code", js({"hook_event_name": "PostToolUseFailure", "tool_name": "Bash",
                                       "error": "Exit code 1\nboom", "tool_input": {"command": "false"},
                                       "session_id": "eq-sess"}), None, "fast"),
        ("not json", b"not json", None, "fast"),
        ("bash grep 30k", js(bash), None, "fast"),
    ]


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

    # Warm the bytecode of the real runner and its handlers once.
    both(root, posttool_payloads()[-1][1], None)
    for name, stdin, setup, expected in posttool_payloads():
        for _attempt in range(2):  # a second try absorbs a slow CI spawn (handler budgets)
            a, b, taken = both(root, stdin, setup)
            same = a == b and taken == expected
            if same:
                break
        failures += not same
        print(f"{'ok  ' if same else 'DIFF'} posttool {name}: path={taken} stdout={len(a[1])}B")
        if not same:
            print("   expected path:", expected)
            print("   run.py:", a[:2])
            print("   toidx :", b[:2])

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
