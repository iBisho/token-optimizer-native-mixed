"""Fork: savings.build_memo computes each savings sub-result once per build.

Inside the block, _build_memoized returns a deep copy of the first result for
the same arguments and since-install context; outside it (and with the native
paths off, as in the rest of the suite) every call computes.
"""
from __future__ import annotations

import sys
from pathlib import Path

import pytest

SCRIPTS = Path(__file__).resolve().parent.parent / "skills" / "token-optimizer" / "scripts"
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

from _measure import savings, savings_story  # noqa: E402


@pytest.fixture
def calls(monkeypatch):
    monkeypatch.setenv("TOKEN_OPTIMIZER_NATIVE_INDEX", "1")
    monkeypatch.delenv("TOKEN_OPTIMIZER_BUILD_MEMO", raising=False)
    seen = []

    def compute(days, since=None):
        def run():
            seen.append((days, since))
            return {"days": days, "rows": [1, 2]}
        return run
    return seen, compute


def test_outside_a_build_every_call_computes(calls):
    seen, compute = calls
    savings._build_memoized("x", (30,), compute(30))
    savings._build_memoized("x", (30,), compute(30))
    assert len(seen) == 2


def test_once_per_build_with_isolated_copies(calls):
    seen, compute = calls
    with savings.build_memo():
        first = savings._build_memoized("x", (30,), compute(30))
        first["rows"].append(3)  # the caller mutates its result
        second = savings._build_memoized("x", (30,), lambda: pytest.fail("recomputed"))
        assert second == {"days": 30, "rows": [1, 2]}
        second["rows"].clear()
        assert savings._build_memoized("x", (30,), lambda: None) == {"days": 30, "rows": [1, 2]}
        assert savings._build_memoized("x", (7,), compute(7)) == {"days": 7, "rows": [1, 2]}
        with savings.build_memo():  # nested: same memo
            savings._build_memoized("x", (30,), lambda: pytest.fail("recomputed"))
        savings._build_memoized("x", (30,), lambda: pytest.fail("recomputed"))
        # the since-install context is part of the key
        savings_story.since_install_summary(
            lambda days: savings._build_memoized("x", (days,), compute(days)), 30, since="2026-01-01")
        # unhashable arguments are never memoized
        savings._build_memoized("x", ([1],), compute(1))
        savings._build_memoized("x", ([1],), compute(1))
    assert seen == [(30, None), (7, None), (30, None), (1, None), (1, None)]
    savings._build_memoized("x", (30,), compute(30))  # the build is over
    assert len(seen) == 6


def test_skipped_comparison_shares_sub_results_not_the_merged_view(calls):
    seen, compute = calls
    with savings.build_memo():
        savings._build_memoized("x", (7, "2026-01-01"), compute(7))
        savings._build_memoized("merged", (7, "2026-01-01"), compute(7))
        token = savings_story._SKIP_COMPARISON.set(True)
        try:
            # Only the merged view reads the flag (its before_after block).
            savings._build_memoized("x", (7, "2026-01-01"), lambda: pytest.fail("recomputed"))
            savings._build_memoized("merged", (7, "2026-01-01"), compute(7))
        finally:
            savings_story._SKIP_COMPARISON.reset(token)
    assert seen == [(7, None), (7, None), (7, None)]


@pytest.mark.parametrize("env", [("TOKEN_OPTIMIZER_NATIVE_INDEX", "0"), ("TOKEN_OPTIMIZER_BUILD_MEMO", "0")])
def test_switched_off(calls, monkeypatch, env):
    seen, compute = calls
    monkeypatch.setenv(*env)
    with savings.build_memo():
        savings._build_memoized("x", (30,), compute(30))
        savings._build_memoized("x", (30,), compute(30))
    assert len(seen) == 2
