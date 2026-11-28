"""Regression tests for the second harness-parity pass.

These tests pin the previously unbudgeted compact/cwd entries.
"""

from __future__ import annotations

import sys
from pathlib import Path

import pytest


REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"
sys.path.insert(0, str(SCRIPTS))

from hook_runtime import resolve_entry_budget  # noqa: E402


@pytest.mark.parametrize(
    ("module", "args", "host_seconds", "expected_seconds", "expected_label"),
    [
        (
            "measure",
            ["dynamic-compact-instructions", "--quiet"],
            20.0,
            2.0,
            "PreCompact:dynamic-compact-instructions",
        ),
        (
            "measure",
            ["compact-capture", "--trigger", "auto", "--quiet"],
            30.0,
            15.0,
            "PreCompact:compact-capture",
        ),
        (
            "measure",
            ["quality-cache", "--force", "--quiet"],
            20.0,
            2.0,
            "PostCompact:quality-cache",
        ),
        (
            "read_cache",
            ["--clear", "--quiet"],
            10.0,
            2.0,
            "cache-clear",
        ),
    ],
)
def test_compact_and_cwd_entries_have_precise_budgets(
    module, args, host_seconds, expected_seconds, expected_label
):
    seconds, label = resolve_entry_budget(module, args)
    assert seconds == expected_seconds
    assert label == expected_label
    assert seconds <= host_seconds / 2.0
