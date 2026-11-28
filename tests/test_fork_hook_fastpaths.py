"""Fork: in-process shortcuts on the Stop and UserPromptSubmit hooks.

* credential_patterns.redact_credentials_deep redacts each distinct string once.
* continuity._topic_token_kept skips the per-character range scan for words whose
  characters are all below U+0300 (Latin, no combining mark, not wide).

Both must give exactly what the plain per-item computation gives.
"""
from __future__ import annotations

import importlib
import itertools
import sys
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

measure = importlib.import_module("measure")
cp = importlib.import_module("credential_patterns")


def _plain_deep(value):
    if isinstance(value, str):
        return cp.redact_credentials(value)
    if isinstance(value, dict):
        return {_plain_deep(k): _plain_deep(v) for k, v in value.items()}
    if isinstance(value, (list, tuple, set, frozenset)):
        return type(value)(_plain_deep(v) for v in value)
    return value


class _Tagged(str):
    pass


def test_deep_redaction_memo_matches_per_string(monkeypatch):
    cp._CUSTOM_STATE = None
    secret = "ghp_" + "a" * 36
    state = {
        "files": ["src/a.py", "src/a.py", f"token={secret}", f"token={secret}"],
        f"key {secret}": ("x", "x", 3, None),
        "nested": [{"cmd": "curl -u admin:hunter2 https://x"}, {"cmd": "curl -u admin:hunter2 https://x"}],
        "set": frozenset({"API_KEY=abcdef123456", "plain"}),
        "tagged": [_Tagged("plain"), "plain"],
    }
    calls = []
    real = cp.redact_credentials
    monkeypatch.setattr(cp, "redact_credentials", lambda t, **kw: calls.append(t) or real(t, **kw))
    got = cp.redact_credentials_deep(state)
    monkeypatch.setattr(cp, "redact_credentials", real)
    assert got == _plain_deep(state)
    assert secret not in repr(got)
    assert len(calls) == len({(type(t), t) for t in calls})  # each distinct string once
    assert type(got["tagged"][0]) is type(cp.redact_credentials(_Tagged("plain")))
    assert type(got["tagged"][1]) is str


def _slow_kept(w):
    m = measure
    cps = [ord(ch) for ch in w if not m._in_ranges(ord(ch), m._TOPIC_MARK_RANGES)]
    if any(c >= m._TOPIC_WIDE_MIN for c in cps):
        return len(cps) >= 2
    if any(not m._in_ranges(c, m._TOPIC_LATIN_RANGES) for c in cps):
        return len(cps) >= 3
    return len(cps) > 3


def test_topic_token_fast_path_matches_the_range_scan():
    below = [chr(c) for c in range(0x300)]
    # The fast path's premise: every char below U+0300 is Latin, not a mark, not wide.
    for ch in below:
        assert not measure._in_ranges(ord(ch), measure._TOPIC_MARK_RANGES)
        assert measure._in_ranges(ord(ch), measure._TOPIC_LATIN_RANGES)
        assert ord(ch) < measure._TOPIC_WIDE_MIN
    words = ["", "a", "abc", "abcd", "café", "naïve", "ÿÿÿ", "ÿÿÿÿ", "x́yz", "кот", "на", "결제", "모듈x",
             "ab̀c", "˿˿˿˿", "̀̀̀̀"]
    words += ["".join(p) for n in range(1, 6) for p in itertools.islice(itertools.product("aé˿", repeat=n), 40)]
    for w in words:
        assert measure._topic_token_kept(w) == _slow_kept(w), repr(w)
