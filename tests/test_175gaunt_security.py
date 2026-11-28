"""Security gauntlet: hook entry points must not leak session markers onto the
parent process's os.environ (runtime markers belong to the child only)."""
import json
from pathlib import Path
import subprocess
import sys

import pytest

SCRIPTS = Path(__file__).resolve().parents[1] / 'skills/token-optimizer/scripts'


# =========================================================================== #
# HIGH: os.environ leak in hook_io.read_stdin_hook_input()
# =========================================================================== #

def test_hook_io_does_not_mutate_os_environ():
    """HIGH: hook_io.read_stdin_hook_input() must not set the parent
    process's os.environ['TOKEN_OPTIMIZER_SESSION_ID'].

    Repro: call read_stdin_hook_input() with a payload containing a
    session_id. Check os.environ afterward.
    Expected (secure): os.environ unchanged
    """
    code = (
        "import sys, os, json\n"
        f"sys.path.insert(0, {str(SCRIPTS)!r})\n"
        "os.environ.pop('TOKEN_OPTIMIZER_SESSION_ID', None)\n"
        "import hook_io\n"
        "hook_io.read_stdin_hook_input()\n"
        "if 'TOKEN_OPTIMIZER_SESSION_ID' in os.environ:\n"
        "    print('LEAKED:' + os.environ['TOKEN_OPTIMIZER_SESSION_ID'])\n"
        "else:\n"
        "    print('CLEAN')\n"
    )
    proc = subprocess.Popen(
        [sys.executable, '-c', code],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        text=True,
    )
    payload = json.dumps({
        'tool_name': 'Bash',
        'session_id': 'leaked-session-id',
    })
    try:
        out, err = proc.communicate(payload, timeout=60)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=60)
        pytest.fail("read_stdin_hook_input hung")
    assert 'LEAKED' not in out, (
        "hook_io.read_stdin_hook_input() mutated os.environ"
        "['TOKEN_OPTIMIZER_SESSION_ID'] in the parent process: "
        + out.strip()
    )


# =========================================================================== #
# HIGH: os.environ leak in bash_compress_hook.main()
# =========================================================================== #

def test_bash_compress_hook_does_not_mutate_os_environ():
    """HIGH: bash_compress_hook.main() must not set the parent process's
    os.environ['CLAUDE_SESSION_ID'].

    Repro: call bash_compress_hook.main() with a PostToolUse payload
    containing a session_id. Check os.environ afterward.
    Expected (secure): os.environ unchanged
    """
    code = (
        "import sys, os, json\n"
        f"sys.path.insert(0, {str(SCRIPTS)!r})\n"
        "os.environ.pop('CLAUDE_SESSION_ID', None)\n"
        "import bash_compress_hook\n"
        "bash_compress_hook.main()\n"
        "if 'CLAUDE_SESSION_ID' in os.environ:\n"
        "    print('LEAKED:' + os.environ['CLAUDE_SESSION_ID'])\n"
        "else:\n"
        "    print('CLEAN')\n"
    )
    proc = subprocess.Popen(
        [sys.executable, '-c', code],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        text=True,
    )
    payload = json.dumps({
        'tool_name': 'Bash',
        'session_id': 'leaked-session-id',
        'tool_response': {'stdout': '', 'exit_code': 0},
    })
    try:
        out, err = proc.communicate(payload, timeout=60)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=60)
        pytest.fail("bash_compress_hook.main() hung")
    assert 'LEAKED' not in out, (
        "bash_compress_hook.main() mutated os.environ['CLAUDE_SESSION_ID'] "
        "in the parent process: " + out.strip()
    )
