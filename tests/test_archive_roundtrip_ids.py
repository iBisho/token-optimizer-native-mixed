"""Archive id and round-trip fidelity.

F9a ``expand`` printed the stored text plus a newline, so it was not byte-identical.
F9b ``$`` in the key regex also matches before a trailing newline, so ``abc\\n``
    was treated as a safe key.
F9c A safe id longer than the filename limit could not be archived at all.

All values are made up. Run: python3 -m pytest tests/test_archive_roundtrip_ids.py -q
"""
import json
import os
import re
import subprocess
import sys
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"
sys.path.insert(0, str(SCRIPTS))

SID = "22222222-2222-2222-2222-222222222222"


def _env(tmp_path):
    env = dict(os.environ)
    env.update({"HOME": str(tmp_path / "home"),
                "USERPROFILE": str(tmp_path / "home"),
                "CLAUDE_CONFIG_DIR": str(tmp_path / "home" / ".claude"),
                "TOKEN_OPTIMIZER_SNAPSHOT_DIR": str(tmp_path / "snap"),
                "TOKEN_OPTIMIZER_RUNTIME": "claude",
                "PYTHONIOENCODING": "utf-8"})
    (tmp_path / "home").mkdir(exist_ok=True)
    return env


def _archive(tmp_path, tool_use_id, body):
    payload = {"tool_name": "mcp__demo__dump", "session_id": SID,
               "tool_use_id": tool_use_id, "tool_input": {},
               "tool_response": body}
    p = subprocess.run([sys.executable, str(SCRIPTS / "archive_result.py")],
                       input=json.dumps(payload), text=True, capture_output=True,
                       env=_env(tmp_path), timeout=120)
    assert p.returncode == 0, p.stderr
    return p


def _expand_bytes(tmp_path, key, sid=SID):
    p = subprocess.run([sys.executable, str(SCRIPTS / "measure.py"), "expand", key,
                        "--session", sid],
                       capture_output=True, env=_env(tmp_path), timeout=120)
    return p


def _key_from(p):
    replacement = json.loads(p.stdout)["hookSpecificOutput"]["updatedMCPToolOutput"]
    return re.search(r"expand ([a-zA-Z0-9_-]+)", replacement).group(1), replacement


# --------------------------------------------------------------------- F9a

def test_expand_returns_stored_text_byte_for_byte(tmp_path):
    body = ("line one\nline two\n" * 400) + "no trailing newline"
    key, _ = _key_from(_archive(tmp_path, "tu_exact", body))
    p = _expand_bytes(tmp_path, key)
    assert p.returncode == 0, p.stderr
    out = p.stdout
    if os.linesep != "\n":  # Windows text mode turns \n into \r\n on the way out
        out = out.replace(os.linesep.encode(), b"\n")
    assert out == body.encode("utf-8")


# --------------------------------------------------------------------- F9b

def test_key_regex_rejects_trailing_newline():
    import archive_result
    assert archive_result._ARCHIVE_KEY_RE.match("abc\n") is None
    assert archive_result._safe_archive_key("abc\n") != "abc\n"
    assert re.fullmatch(r"[a-zA-Z0-9_-]+", archive_result._safe_archive_key("abc\n"))


def test_archive_with_newline_id_prints_a_runnable_pointer(tmp_path):
    p = _archive(tmp_path, "abc\n", "payload\n" * 1000)
    key, replacement = _key_from(p)
    assert key != "abc"
    assert "\n" not in key
    assert (tmp_path / "snap" / "tool-archive" / SID / f"{key}.json").is_file()
    assert _expand_bytes(tmp_path, key).returncode == 0


def test_expand_rejects_trailing_newline_key(tmp_path):
    _archive(tmp_path, "abc", "payload\n" * 1000)
    # "abc\n" is not a valid key; it must not resolve to the "abc" entry.
    p = _expand_bytes(tmp_path, "abc\n")
    assert p.returncode != 0
    assert b"Invalid tool_use_id" in p.stderr


# --------------------------------------------------------------------- F9c

@pytest.mark.parametrize("n", [129, 300])
def test_overlong_safe_id_is_archived_under_a_digest(tmp_path, n):
    tid = "a" * n
    p = _archive(tmp_path, tid, "payload\n" * 1000)
    key, replacement = _key_from(p)
    assert key != tid and len(key) <= 128
    assert (tmp_path / "snap" / "tool-archive" / SID / f"{key}.json").is_file()
    assert "Failed to archive" not in p.stderr
    assert _expand_bytes(tmp_path, key).returncode == 0


def test_id_at_the_limit_keeps_its_own_name(tmp_path):
    import archive_result
    assert archive_result._safe_archive_key("a" * 128) == "a" * 128
    assert archive_result._safe_archive_key("a" * 129) != "a" * 129


def test_distinct_overlong_ids_do_not_collide():
    import archive_result
    a = archive_result._safe_archive_key("x" * 200 + "1")
    b = archive_result._safe_archive_key("x" * 200 + "2")
    assert a != b


# --------------------------------------------------------------------- F9d

def test_sentinel_text_in_the_input_cannot_shift_placeholders():
    from credential_patterns import redact_credentials
    sentinel = "\x00\x01REDACTED\x00\x01"
    secret = "ghp_" + "Zx9Qm2Lp7Rt4Vb8Nc3Hj6Ks1Wd5Yf0Ga2Eu7"[:36]
    text = f"A{sentinel} B [CREDENTIAL REDACTED: JWT] C {secret} D"
    out = redact_credentials(text)
    assert secret not in out
    # The input's own sentinel text is data: it stays where it was, and the
    # real placeholder stays where it was.
    assert out.startswith(f"A{sentinel} B [CREDENTIAL REDACTED: JWT] C ")
    assert out.count(sentinel) == 1
    assert out.endswith(" D")


def test_repeated_sentinel_text_with_several_placeholders_stays_put():
    from credential_patterns import redact_credentials
    sentinel = "\x00\x01REDACTED\x00\x01"
    text = (f"{sentinel}[CREDENTIAL REDACTED: JWT]{sentinel}"
            f"[CREDENTIAL REDACTED: AWS access key]{sentinel}")
    assert redact_credentials(text) == text
