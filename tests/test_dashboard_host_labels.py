"""The Overview component rows keep the Claude Code surfaces.

Claude Code loads CLAUDE.md, MEMORY.md and slash commands at session start, so
the Overview must keep those rows alongside skills, MCP tools and the core
system prompt.
"""
import json
import shutil
import subprocess
from pathlib import Path

import pytest

TEMPLATE = Path(__file__).resolve().parents[1] / "skills/token-optimizer/assets/dashboard.html"


def _components(runtime):
    node = shutil.which("node")
    if not node:
        pytest.skip("Node required to execute the dashboard renderer")
    html = TEMPLATE.read_text(encoding="utf-8")
    start = html.index("function getComponentDetails(")
    end = html.index("/* ========== DASHBOARD CONTROLLER")
    script = (
        html[start:end]
        + "\nconst data = JSON.parse(process.argv[2]);"
        + "\nprocess.stdout.write(JSON.stringify(getComponentDetails(data).map(c => c.key)));"
    )
    payload = {
        "runtime": runtime,
        "runtime_label": runtime.title(),
        "snapshot": {"components": {}, "component_details": {}},
    }
    result = subprocess.run(
        [node, "-", json.dumps(payload)],
        input=script, capture_output=True, text=True, check=True,
    )
    return json.loads(result.stdout)


def test_claude_keeps_its_instruction_memory_and_command_rows():
    keys = _components("claude")
    assert keys == ["claude_md", "memory_md", "skills", "commands", "mcp_tools", "core_system"]


def test_template_keeps_claude_pointers():
    html = TEMPLATE.read_text(encoding="utf-8")
    assert "Run /token-optimizer" in html
    assert "~/.claude/_backups/skills-archived-DATE/" in html
