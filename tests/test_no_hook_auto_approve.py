#!/usr/bin/env python3
"""No Token Optimizer hook may approve a command that can write or delete.

A PreToolUse hook that answers "allow" approves the call outright: the user's
permission prompt and Claude Code's auto mode classifier are both skipped. The
Bash hook used to return "allow" for everything on the compression whitelist,
which includes `find -delete`, cloud CLIs and `git branch -D`.

Two rules are pinned here:
  1. On Claude Code the PreToolUse Bash hook prints nothing, for any command.
  2. The shared auto-approval gate is limited to commands that cannot write,
     delete or run other programs.
"""

from __future__ import annotations

import json
import os
import subprocess
import sys
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"
BASH_HOOK = SCRIPTS / "bash_hook.py"
sys.path.insert(0, str(SCRIPTS))

import bash_whitelist  # noqa: E402

# On the compression whitelist, and able to delete, write or run code.
DESTRUCTIVE_WHITELISTED = [
    "find /srv/data -delete",
    "find . -name x -fprint out.txt",
    "git branch -D main",
    "git diff --output=/etc/hosts",
    "git log --output=notes.txt",
    "aws s3 rm s3://bucket --recursive",
    "aws ec2 terminate-instances --instance-ids i-123",
    "gcloud projects delete my-project --quiet",
    "az group delete --name prod --yes",
    "python3 -m pip install some-package",
    "bun run anything.ts",
    "deno run -A script.ts",
    "rg --pre ./run.sh pattern",
    "tree -o listing.txt",
    "eslint --fix .",
    "mvn deploy",
    "docker pull image",
    "GIT_DIR=/elsewhere git status",
]
INSPECTION_ONLY = ["ls -la", "git status", "git log --oneline -5", "rg pattern src", "wc -l file"]


def _run_bash_hook(command: str, tmp_home: Path) -> subprocess.CompletedProcess:
    env = {**os.environ, "CLAUDE_CONFIG_DIR": str(tmp_home)}
    env.pop("CLAUDE_PLUGIN_ROOT", None)
    env.pop("TOKEN_OPTIMIZER_BASH_COMPRESS", None)
    payload = json.dumps({
        "session_id": "test-session",
        "cwd": str(tmp_home),
        "hook_event_name": "PreToolUse",
        "permission_mode": "auto",
        "tool_name": "Bash",
        "tool_input": {"command": command},
    })
    return subprocess.run([sys.executable, str(BASH_HOOK), "--quiet"], input=payload,
                          capture_output=True, text=True, env=env, timeout=30)


@pytest.mark.parametrize("command", DESTRUCTIVE_WHITELISTED + INSPECTION_ONLY + ["rm -rf /srv/data"])
def test_claude_code_bash_hook_never_answers(command, tmp_path):
    result = _run_bash_hook(command, tmp_path)
    assert result.returncode == 0
    assert result.stdout == "", "PreToolUse Bash hook must stay silent on Claude Code"


def test_claude_code_pretooluse_scripts_never_emit_allow():
    """Nothing wired to Claude Code's PreToolUse may print an allow decision."""
    hooks = json.loads((REPO / "hooks" / "hooks.json").read_text(encoding="utf-8"))
    wired = set()
    for group in hooks["hooks"].get("PreToolUse", []):
        for hook in group.get("hooks", []):
            for token in hook.get("command", "").split():
                name = token.strip('";').rsplit("/", 1)[-1]
                if name.endswith(".py") and name != "run.py" and (SCRIPTS / name).is_file():
                    wired.add(name)
    assert {"read_cache.py", "refetch_guard.py"} <= wired
    # bash_hook.py must stay UNWIRED: its main() is deliberately silent (a
    # hook "allow" would skip the permission prompt), so registering it only
    # taxed every Bash call with a no-op Python process.
    assert "bash_hook.py" not in wired
    for name in sorted(wired - {"measure.py"}):
        source = (SCRIPTS / name).read_text(encoding="utf-8")
        assert '"permissionDecision": "allow"' not in source, name
        assert "permission_decision=\"allow\"" not in source, name
        assert '_emit_pretool_response("allow"' not in source, name
        assert '_emit_pretool_response(\n        "allow"' not in source, name


@pytest.mark.parametrize("relative", [
    "hooks/hooks.json",
    "skills/token-optimizer/examples/hooks-starter.json",
])
def test_no_manifest_registers_the_silent_bash_hook(relative):
    """Keep the shared gate module, but never spawn its no-op CLI per Bash call."""
    doc = json.loads((REPO / relative).read_text(encoding="utf-8"))
    for event, groups in doc["hooks"].items():
        for group in groups:
            for hook in group.get("hooks", []):
                assert "bash_hook.py" not in hook.get("command", ""), (relative, event)


@pytest.mark.parametrize("command", DESTRUCTIVE_WHITELISTED)
def test_destructive_whitelisted_commands_are_not_auto_approvable(command):
    assert bash_whitelist.is_auto_approvable(command) is False


@pytest.mark.parametrize("command", INSPECTION_ONLY)
def test_inspection_commands_are_auto_approvable(command):
    assert bash_whitelist.is_auto_approvable(command) is True
