"""detect_runtime() caches its answer for the whole process. A test that sets a
bad override must not leave that cached answer, or its once-per-process
warning state, for the tests after it. The two tests below run in file order;
the second fails if the first one's cached call leaks.
"""
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent / "skills" / "token-optimizer" / "scripts"))
import importlib  # noqa: E402


def _env():
    # Resolve through sys.modules at call time: earlier files that pop and
    # re-import runtime_env leave a duplicate instance, and the bound name
    # would keep a stale cache the conftest cleanup never sees (CI afab5255).
    return importlib.import_module("runtime_env")


def test_a_sets_a_bad_override_and_leaves_without_cleaning(monkeypatch):
    monkeypatch.setenv("TOKEN_OPTIMIZER_RUNTIME", "not-a-runtime")
    _env().detect_runtime.cache_clear()
    assert _env().detect_runtime() == "claude"
    assert _env().detect_runtime.cache_info().currsize == 1


def test_b_next_test_starts_with_an_empty_cache(monkeypatch):
    monkeypatch.setenv("TOKEN_OPTIMIZER_RUNTIME", "claude")
    assert _env().detect_runtime.cache_info().currsize == 0
    assert _env().detect_runtime() == "claude"
