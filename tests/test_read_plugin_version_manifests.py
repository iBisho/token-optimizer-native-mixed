"""`_read_plugin_version` probes only the shipped plugin root (#357).

The reader used to walk every ancestor directory of measure.py looking for
.claude-plugin/plugin.json. That could select an unrelated parent project's
manifest, and it stats real home directories during tests. It now derives the
plugin root from the fixed <root>/skills/token-optimizer/scripts/measure.py
layout and falls back to the default for any other layout.
"""
from __future__ import annotations

import importlib.util
import json
import sys
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parents[1]
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"
sys.path.insert(0, str(SCRIPTS))

from helpers.measure_split import exec_source_module as _split_exec_module  # noqa: E402
from _measure import daemon  # noqa: E402


@pytest.fixture()
def measure(tmp_path, monkeypatch):
    monkeypatch.setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", str(tmp_path / "data"))
    monkeypatch.syspath_prepend(str(SCRIPTS))
    sys.modules.pop("measure", None)
    spec = importlib.util.spec_from_file_location("measure", SCRIPTS / "measure.py")
    mod = importlib.util.module_from_spec(spec)
    sys.modules["measure"] = mod
    _split_exec_module(mod)
    yield mod
    sys.modules.pop("measure", None)


def _fake_layout(tmp_path, *, claude=None):
    """A fake plugin root with the given manifest; returns the facade __file__."""
    root = tmp_path / "plugin"
    if claude is not None:
        d = root / ".claude-plugin"
        d.mkdir(parents=True)
        (d / "plugin.json").write_text(json.dumps({"version": claude}), encoding="utf-8")
    fake = root / "skills" / "token-optimizer" / "scripts" / "measure.py"
    fake.parent.mkdir(parents=True)
    fake.write_text("", encoding="utf-8")
    return fake


def test_plugin_root_manifest_is_found(measure, monkeypatch, tmp_path):
    fake = _fake_layout(tmp_path, claude="5.13.81")
    monkeypatch.setattr(measure, "__file__", str(fake))
    assert daemon._read_plugin_version() == "5.13.81"


def test_no_manifest_falls_back_to_default(measure, monkeypatch, tmp_path):
    fake = _fake_layout(tmp_path)
    monkeypatch.setattr(measure, "__file__", str(fake))
    assert daemon._read_plugin_version(default="0.0.0") == "0.0.0"


def test_parent_project_manifest_is_not_picked_up(measure, monkeypatch, tmp_path):
    # A manifest above the plugin root - a parent project, or one in the user
    # profile when pytest tmp lives there - must never be selected. Only the
    # plugin root of the shipped layout counts.
    outer = tmp_path / ".claude-plugin"
    outer.mkdir()
    (outer / "plugin.json").write_text(json.dumps({"version": "9.9.9"}), encoding="utf-8")
    fake = _fake_layout(tmp_path / "nested" / "deeper")
    monkeypatch.setattr(measure, "__file__", str(fake))
    assert daemon._read_plugin_version(default="0.0.0") == "0.0.0"


def test_non_shipped_layout_falls_back_without_probing(measure, monkeypatch, tmp_path):
    # A measure.py outside <root>/skills/token-optimizer/scripts/ is a
    # skill-only install: fall back without probing its directories at all.
    d = tmp_path / ".claude-plugin"
    d.mkdir()
    (d / "plugin.json").write_text(json.dumps({"version": "9.9.9"}), encoding="utf-8")
    fake = tmp_path / "random" / "measure.py"
    fake.parent.mkdir()
    fake.write_text("", encoding="utf-8")
    monkeypatch.setattr(measure, "__file__", str(fake))
    assert daemon._read_plugin_version(default="0.0.0") == "0.0.0"


def test_unparseable_manifest_falls_back(measure, monkeypatch, tmp_path):
    root = tmp_path / "plugin"
    d = root / ".claude-plugin"
    d.mkdir(parents=True)
    (d / "plugin.json").write_text("{not json", encoding="utf-8")
    fake = root / "skills" / "token-optimizer" / "scripts" / "measure.py"
    fake.parent.mkdir(parents=True)
    fake.write_text("", encoding="utf-8")
    monkeypatch.setattr(measure, "__file__", str(fake))
    assert daemon._read_plugin_version(default="0.0.0") == "0.0.0"
