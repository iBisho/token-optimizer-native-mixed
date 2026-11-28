"""Windows sweep for 5.13.59 (#278 follow-up and the runtime sweep). Each
planted bug brings one back; the listed tests must go red.

Shape: (name, [test node ids], file_relpath, [(old, new), ...]).
"""

MEASURE = "skills/token-optimizer/scripts/measure.py"
CLAUDE_HOOKS = "hooks/hooks.json"
W = "tests/test_hook_wire_contract.py"
P = "tests/test_windows_pid_liveness.py"
S = "tests/test_windows_settings_hook_interpreter.py"
D = "tests/test_windows_dashboard_launcher_cmd.py"
PL = "tests/test_python_launcher_windows_pythonw.py"
PY_LAUNCHER = "hooks/python-launcher.sh"
NP = "tests/test_python_launcher_no_python3_issue21.py"

MUTATIONS = [
    ("Claude plugin hooks on Windows lose the new version after an update",
     [W + "::test_claude_plugin_hooks_survive_an_upgrade_with_a_windows_style_root"],
     CLAUDE_HOOKS,
     [('${D%[/\\\\\\\\]*}', '${D%/*}')]),
    ("Windows conda Pythons are refused by the hook launcher",
     [PL + "::test_safe_prefix_accepts_default_windows_conda_scoop_uv_installs"],
     PY_LAUNCHER,
     [("        /[a-zA-Z]/Users/*/miniconda3/*|/[a-zA-Z]/Users/*/anaconda3/*)   return 0 ;;\n", "")]),
    ("#21 hook launcher gives up when Windows has python but no python3",
     [NP + "::test_only_python_on_path_is_used"],
     PY_LAUNCHER,
     [('if py=$(find_interpreter "python"); then', "if false; then")]),
    ("#21 hook launcher gives up when Windows has only the py launcher",
     [NP + "::test_only_the_py_launcher_on_path_runs_py_dash_3"],
     PY_LAUNCHER,
     [('if pyl=$(find_interpreter "py"); then', "if false; then")]),
]
