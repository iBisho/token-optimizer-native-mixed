#!/usr/bin/env python3
"""Pins the script-locating preamble of the slash-command / skill markdown files.

Each file carries a bash preamble that locates measure.py (or fleet.py) before
running it. This build supports Claude Code only, so the preamble searches the
Claude locations and never resolves or exports a runtime of its own.

Run: python3 -m pytest tests/test_command_runtime_detection.py -v
"""

import re
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent

# Markdown files that carry the script-locating preamble.
COMMAND_FILES = [
    "commands/quick.md",
    "commands/health.md",
    "commands/next.md",
    "commands/pilot-report.md",
    "commands/apply-safe.md",
]
PREAMBLE_FILES = COMMAND_FILES + [
    "skills/token-coach/SKILL.md",
    "skills/fleet-auditor/SKILL.md",
    "skills/token-dashboard/SKILL.md",
]


def _read(rel):
    return (REPO / rel).read_text(encoding="utf-8")


@pytest.mark.parametrize("rel", PREAMBLE_FILES)
def test_search_loop_covers_the_claude_locations(rel):
    text = _read(rel)
    for loc in ('"$HOME/.claude/skills"', '"$HOME/.claude/plugins/cache"',
                '"$HOME/.claude/token-optimizer"'):
        assert loc in text, f"{rel}: script-search loop lost {loc}"


@pytest.mark.parametrize("rel", PREAMBLE_FILES)
def test_preamble_resolves_no_runtime(rel):
    """No runtime-detection block and no runtime override on a run line: the
    plugin always runs as Claude Code."""
    text = _read(rel)
    assert 'RUNTIME="${TOKEN_OPTIMIZER_RUNTIME' not in text, (
        f"{rel}: runtime-detection preamble is back")
    assert re.search(r"\bexport TOKEN_OPTIMIZER_RUNTIME\b", text) is None, (
        f"{rel}: exports TOKEN_OPTIMIZER_RUNTIME")
    assert re.search(r"TOKEN_OPTIMIZER_RUNTIME=\S+\s+python3", text) is None, (
        f"{rel}: a run line pins TOKEN_OPTIMIZER_RUNTIME")


# Docs whose resolver block echoes resolved values for later commands. The
# echoes must stay off stdout — a --json command chained in the same Bash call
# keeps parseable stdout only when the echoes go to stderr — and must be
# paste-safe (printf %q), because a bare `echo "MEASURE_PY=$MEASURE_PY"` prints
# a spaced Windows path unquoted and word-splits when the agent reuses it.
ECHO_DOCS = [
    "skills/token-dashboard/SKILL.md",
    "skills/token-coach/SKILL.md",
    "skills/token-optimizer/SKILL.md",
    "skills/fleet-auditor/SKILL.md",
]
_RESOLVED_VAR_RE = re.compile(
    r"\$(?:MEASURE_PY|PY|COACH_DIR|FLEET_PY|RUNTIME|COORD_PATH|TO_LAUNCHER|PULL_PY|BACKUP_DIR)\b")


@pytest.mark.parametrize("rel", ECHO_DOCS)
def test_resolver_echoes_stay_off_stdout_and_paste_safe(rel):
    for lineno, line in enumerate(_read(rel).splitlines(), 1):
        s = line.strip()
        m = re.search(r"\b(?:echo|printf)\b", s)
        if not m:
            continue
        # Only the echo/printf tail matters: a resolved var inside the
        # `[ -z "$VAR" ]` guard or an earlier command on the line is not
        # something the echo prints.
        emitted = s[m.start():]
        if not _RESOLVED_VAR_RE.search(emitted):
            continue
        assert ">&2" in emitted, (
            f"{rel}:{lineno}: resolver echo writes to stdout — a --json command "
            f"chained in the same Bash call becomes unparseable: {s}"
        )
        assert not re.match(r'echo "[A-Z_]+=[$]', emitted), (
            f"{rel}:{lineno}: bare VAR=value echo is not paste-safe on spaced "
            f"paths; use printf 'NAME=%q\\n' \"$VAR\" >&2: {s}"
        )
