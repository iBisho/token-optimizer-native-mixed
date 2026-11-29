---
description: Show your pilot report: capacity gain, savings since install and the last 7 days.
---

# Pilot report

Run this, and show its output unchanged. Add nothing.

```bash
# This plugin's copy; else the newest plugin-cache install, else ~/.claude/skills.
TO_ROOT="${CLAUDE_PLUGIN_ROOT}"; _cfg="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
[ -f "$TO_ROOT/skills/token-optimizer/scripts/measure.py" ] || TO_ROOT="$(ls -d "$_cfg"/plugins/cache/*/token-optimizer/*/ 2>/dev/null | sort -V | tail -n 1)"
[ -f "${TO_ROOT%/}/skills/token-optimizer/scripts/measure.py" ] || TO_ROOT="$(cd -P "$_cfg/skills/token-optimizer/../.." 2>/dev/null && pwd)"
TO_ROOT="${TO_ROOT%/}"; MEASURE_PY="$TO_ROOT/skills/token-optimizer/scripts/measure.py"; TO_LAUNCHER="$TO_ROOT/hooks/python-launcher.sh"
if [ ! -f "$MEASURE_PY" ]; then echo "[Error] measure.py not found. Is Token Optimizer installed?"; exit 1; fi
# The launcher runs pythonw.exe on Windows, so no console window flashes.
bash "$TO_LAUNCHER" "$MEASURE_PY" pilot-report
```
