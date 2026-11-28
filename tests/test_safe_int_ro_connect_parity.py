"""Parity test: every copy of _safe_int must use the same hardened pattern, so
a fix applied to one copy and not the others is a red test.

H-1: _safe_int silently returned 0 for float-shaped strings like "1234.0",
zeroing token counts. This test scans every copy and verifies it parses
through float() first.

The test is structural (source scan, not import) so it catches a new copy
pasted with the old pattern even if no test imports that module.
"""
import importlib
import os
import re
import sys

import pytest

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SCRIPTS = os.path.join(REPO_ROOT, "skills", "token-optimizer", "scripts")

# Files that contain a _safe_int definition with a default parameter.
_SAFE_INT_FILES = [
    "structure_replay.py",
]


def _read(rel: str) -> str:
    with open(os.path.join(SCRIPTS, rel), "r", encoding="utf-8") as f:
        return f.read()


def test_safe_int_all_copies_parse_through_float():
    """H-1: every _safe_int copy must use int(float(value)), not int(value).

    int("1234.0") raises ValueError, silently returning the default (0) and
    zeroing token counts. int(float("1234.0")) correctly returns 1234.
    """
    missing = []
    for fname in _SAFE_INT_FILES:
        src = _read(fname)
        if "def _safe_int" not in src:
            missing.append(fname)
            continue
        match = re.search(r"def _safe_int\(.*?\n((?:    .*\n|    \n)+)", src)
        if not match:
            missing.append(f"{fname} (could not extract body)")
            continue
        body = match.group(1)
        if "int(float(" not in body:
            missing.append(f"{fname} (no int(float()) in body)")
        if "OverflowError" not in body:
            missing.append(f"{fname} (no OverflowError guard)")
    assert not missing, (
        "_safe_int copies missing the int(float()) + OverflowError fix:\n  "
        + "\n  ".join(missing)
        + "\n\nApply int(float(value)) and add OverflowError to the except tuple."
    )


# ---------------------------------------------------------------------------
# M-7: parametrized tests for _safe_int float-string parsing.
# Imports each module and calls _safe_int directly.
# ---------------------------------------------------------------------------
sys.path.insert(0, SCRIPTS)


@pytest.mark.parametrize("fname", _SAFE_INT_FILES)
def test_safe_int_parses_float_string(fname):
    """M-7: _safe_int("1234.0") must return 1234, not 0 (the default)."""
    mod_name = fname.replace(".py", "")
    if mod_name in sys.modules:
        mod = sys.modules[mod_name]
    else:
        try:
            mod = importlib.import_module(mod_name)
        except ImportError:
            pytest.skip(f"cannot import {mod_name} (missing dependency)")
    safe_int = getattr(mod, "_safe_int", None)
    if safe_int is None:
        pytest.skip(f"{mod_name} has no _safe_int")
    assert safe_int("1234.0") == 1234
    assert safe_int("1234") == 1234
    assert safe_int(None) == 0
    assert safe_int("not a number") == 0
    assert safe_int(float("inf")) == 0
