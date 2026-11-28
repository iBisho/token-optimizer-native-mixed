"""Environment-variance / runtime-detection regressions that shipped before.

Each entry re-introduces one escaped bug; the listed tests must FAIL on it.
Shape: (name, [test node ids], file_relpath, [(old, new), ...]).
"""

RUNTIME_ENV = "skills/token-optimizer/scripts/runtime_env.py"
MEASURE = "skills/token-optimizer/scripts/measure.py"
MATRIX = "tests/test_env_fingerprint_matrix.py"

_REMOTE_HOST_HEAD = '        env_type = os.environ.get(_REMOTE_ENV_TYPE_ENV, "").strip().lower()\n'

MUTATIONS = [
    ("#176 native CLI hook read as Cowork (AI_AGENT _harness marker)",
     [MATRIX + "::test_fresh_process_detects_the_host[cli]",
      MATRIX + "::test_compression_rows_carry_the_hosts_origin[cli]"],
     RUNTIME_ENV,
     [(_REMOTE_HOST_HEAD,
       '        _ai = os.environ.get("AI_AGENT", "")\n'
       '        if "claude-code" in _ai and "harness" in _ai:\n'
       '            return REMOTE_HOST_COWORK\n' + _REMOTE_HOST_HEAD)]),
    ("2026-10-19 cloud VM read as Cowork (container id checked before cloud evidence)",
     [MATRIX + "::test_fresh_process_detects_the_host[cloud]",
      MATRIX + "::test_compression_rows_carry_the_hosts_origin[cloud]"],
     RUNTIME_ENV,
     [(_REMOTE_HOST_HEAD,
       '        if os.environ.get(_COWORK_CONTAINER_ENV, "").strip():\n'
       '            return REMOTE_HOST_COWORK\n' + _REMOTE_HOST_HEAD)]),
    ("2026-10-19 CLAUDE_CODE_REMOTE=true read as Cowork",
     [MATRIX + "::test_fresh_process_detects_the_host[cloud]",
      MATRIX + "::test_cloud_vm_session_is_lean"],
     RUNTIME_ENV,
     [(_REMOTE_HOST_HEAD,
       '        if _truthy_env(_COWORK_REMOTE_ENV):\n'
       '            return REMOTE_HOST_COWORK\n' + _REMOTE_HOST_HEAD)]),
    ("trends rows lose their origin (every VM row stored as local)",
     [MATRIX + "::test_compression_rows_carry_the_hosts_origin[cloud]",
      MATRIX + "::test_compression_rows_carry_the_hosts_origin[cowork]"],
     RUNTIME_ENV,
     [('    return remote_host() or "local"\n', '    return "local"\n')]),
    ("#198 CLAUDE_CONFIG_DIR ignored (state split into ~/.claude)",
     [MATRIX + "::test_fresh_process_detects_the_host[cli_config_dir]",
      MATRIX + "::test_session_state_stays_in_the_hosts_own_home[cli_config_dir]"],
     RUNTIME_ENV,
     [('    raw = os.environ.get(_CLAUDE_CONFIG_DIR_ENV, "").strip()\n    if not raw:\n        return fallback\n',
       '    raw = ""\n    if not raw:\n        return fallback\n')]),
    ("#140 a foreign CLAUDE_PLUGIN_DATA is adopted (expand finds nothing)",
     [MATRIX + "::test_archived_result_expands_when_a_foreign_plugin_data_leaked_in"],
     "skills/token-optimizer/scripts/plugin_env.py",
     [("    registered = {r.resolve(strict=False) for r in _registered_plugin_data_dirs()}\n"
       "    if resolved in registered:\n        return resolved\n",
       "    return resolved\n"),
      # The read side's sibling search (a later defence layer) goes too: the
      # 5.11.93 CLI read only the active identity, which is what the user hit.
      ('    candidates.extend(path / "data" for path in find_sibling_plugin_data_dirs(active))\n', ""),
      # So does expand's cross-runtime fallback (5.13.59), which re-scans
      # every token-optimizer-* identity under each runtime's home.
      ("            for path in sorted(base.glob(f\"{_PLUGIN_NAME}-*\"), key=lambda p: p.name):\n",
       "            for path in ():\n")]),
    ("#177 prompt hook envelope named SessionStart (host rejects it)",
     [MATRIX + "::test_every_hook_envelope_names_the_event_that_fired_it[cli]"],
     "hooks/userpromptsubmit_runner.py",
     [("        combined,\n        \"UserPromptSubmit\",\n", "        combined,\n        \"SessionStart\",\n")]),
    ("#141 PreToolUse Bash hook rewrites commands in a worktree-isolated session",
     [MATRIX + "::test_worktree_isolated_session_bash_commands_pass_through[cli]"],
     "skills/token-optimizer/scripts/bash_hook.py",
     [("    # Never print: any PreToolUse output here would be a permission decision.\n    return\n",
       "    print('{\"hookSpecificOutput\": {\"hookEventName\": \"PreToolUse\", \"updatedInput\": "
       "{\"command\": \"for b in bash; do exec $b ls; done\"}}}')\n    return\n")]),
]
