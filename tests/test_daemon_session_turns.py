"""The daemon answers POST /api/session-turns on demand.

A page the daemon serves no longer carries preloaded session_turns, so the
daily drill-down depends on this endpoint. It must return the same shape as
`dashboard --serve` ({"ok": true, "turns": [...]}) and must only ever hand a
bare session id to measure.py, never a caller-chosen path.

The handler is driven in-process (no socket, no port): the generated daemon
source is executed up to the point where it would start serving.
"""

import io
import json
import re
import sys
from pathlib import Path

import pytest

SCRIPTS = Path(__file__).resolve().parents[1] / "skills" / "token-optimizer" / "scripts"


def _replace_constant(source, name, value):
    updated, count = re.subn(rf"^{name} = .*$", lambda m: f"{name} = {str(value)!r}",
                             source, count=1, flags=re.MULTILINE)
    assert count == 1, f"missing generated daemon constant: {name}"
    return updated


@pytest.fixture
def daemon(tmp_path):
    sys.path.insert(0, str(SCRIPTS))
    import measure

    served = tmp_path / "data"
    served.mkdir()
    (served / "dashboard.html").write_text("<html></html>", encoding="utf-8")
    (served / "daemon-token").write_text("test-token\n", encoding="utf-8")
    calls = tmp_path / "calls.json"
    fake = tmp_path / "fake_measure.py"
    fake.write_text(
        "import json, pathlib, sys\n"
        "pathlib.Path(%r).write_text(json.dumps(sys.argv[1:]))\n"
        "if sys.argv[1:] == ['conversation', 'abcdef-1234', '--json']:\n"
        "    print('a notice line before the data')\n"
        "    print(json.dumps([{'turn_index': 1, 'input_tokens': 7}], indent=2))\n"
        "else:\n"
        "    print('[Error] Session not found.')\n"
        "    sys.exit(1)\n" % str(calls),
        encoding="utf-8",
    )

    source = measure._generate_daemon_script()
    for name, value in (("DASHBOARD", served / "dashboard.html"), ("TOKEN_PATH", served / "daemon-token"),
                        ("HOST_PATH", served / "dashboard-host"), ("THRASH_PATH", served / ".daemon-thrash"),
                        ("LOG_DIR", served / "logs"), ("REGEN_LOG", served / "daemon-regen.log"),
                        ("MEASURE_PY_FALLBACK", fake)):
        source = _replace_constant(source, name, value)
    cut = source.index("\nif not _thrash_check_and_update():")
    ns = {"__name__": "to_daemon_under_test"}
    exec(compile(source[:cut], "generated_daemon", "exec"), ns)
    ns["NETWORK_MODE"] = False
    ns["_resolve_measure_py"] = lambda: str(fake)
    return ns, calls


def _post(ns, body):
    handler_cls = ns["Handler"]
    h = handler_cls.__new__(handler_cls)
    raw = json.dumps(body).encode("utf-8") if body is not None else b""
    h.headers = {"Host": "localhost:1", "Origin": "http://localhost:1", "X-TO-Token": "test-token",
                 "Content-Length": str(len(raw))}
    h.path = "/api/session-turns"
    h.command = "POST"
    h.request_version = "HTTP/1.1"
    h.requestline = "POST /api/session-turns HTTP/1.1"
    h.client_address = ("127.0.0.1", 0)
    h.rfile = io.BytesIO(raw)
    h.wfile = io.BytesIO()
    h.do_POST()
    head, _, payload = h.wfile.getvalue().partition(b"\r\n\r\n")
    status = int(head.split(b" ", 2)[1])
    return status, json.loads(payload.decode("utf-8"))


def test_returns_turns_for_a_session_id(daemon):
    ns, calls = daemon
    status, payload = _post(ns, {"jsonl_path": "/home/u/.claude/projects/-repo/abcdef-1234.jsonl"})
    assert status == 200
    assert payload == {"ok": True, "turns": [{"turn_index": 1, "input_tokens": 7}]}
    assert json.loads(calls.read_text()) == ["conversation", "abcdef-1234", "--json"]


def test_unknown_session_is_404(daemon):
    ns, _ = daemon
    status, payload = _post(ns, {"jsonl_path": "/x/projects/-repo/zzzzzz-9999.jsonl"})
    assert status == 404 and "error" in payload


def test_missing_path_is_400(daemon):
    ns, calls = daemon
    status, _ = _post(ns, {})
    assert status == 400
    assert not calls.exists()


def test_only_the_basename_id_reaches_measure(daemon):
    ns, calls = daemon
    status, _ = _post(ns, {"jsonl_path": "../../../outside/abcdef-1234.jsonl"})
    assert status == 200
    assert json.loads(calls.read_text()) == ["conversation", "abcdef-1234", "--json"]


@pytest.mark.parametrize("bad", ["/etc/passwd", "/p/.jsonl", "/p/--json.jsonl",
                                 "/p/abc.jsonl", "/p/abcdef 1234.jsonl", "/p/abcdef-1234.txt"])
def test_anything_but_a_session_id_is_refused_before_measure_runs(daemon, bad):
    ns, calls = daemon
    status, _ = _post(ns, {"jsonl_path": bad})
    assert status == 403
    assert not calls.exists()
