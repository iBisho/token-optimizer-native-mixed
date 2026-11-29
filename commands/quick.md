---
description: Runs a 10-second context health check with a quality score and the top issues. Use for a fast pulse on the current session.
---

# Quick Context Check

Fast health check. Show the user where they stand in under 10 lines.

## Steps

1. Run:
```bash
# This plugin's copy; else the newest plugin-cache install, else ~/.claude/skills.
TO_ROOT="${CLAUDE_PLUGIN_ROOT}"; _cfg="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
[ -f "$TO_ROOT/skills/token-optimizer/scripts/measure.py" ] || TO_ROOT="$(ls -d "$_cfg"/plugins/cache/*/token-optimizer/*/ 2>/dev/null | sort -V | tail -n 1)"
[ -f "${TO_ROOT%/}/skills/token-optimizer/scripts/measure.py" ] || TO_ROOT="$(cd -P "$_cfg/skills/token-optimizer/../.." 2>/dev/null && pwd)"
TO_ROOT="${TO_ROOT%/}"; MEASURE_PY="$TO_ROOT/skills/token-optimizer/scripts/measure.py"; TO_LAUNCHER="$TO_ROOT/hooks/python-launcher.sh"
if [ ! -f "$MEASURE_PY" ]; then echo "[Error] measure.py not found. Is Token Optimizer installed?"; exit 1; fi
# The launcher runs pythonw.exe on Windows, so no console window flashes.
bash "$TO_LAUNCHER" "$MEASURE_PY" quick --json
```

2. Parse the JSON output and present concisely:
   - Context overhead: X tokens (Y% of context window)
   - Quality score: N/100 (letter grade)
   - Top 3 offenders with estimated savings (if any)
   - Degradation risk (from the MRCR curve data)

3. Keep the response under 10 lines. This is a quick pulse check, not a full audit.

4. Based on quality score, suggest next action:
   - Score 85+: "Context is clean. No action needed."
   - Score 70-84: "Context is good but has some bloat. Consider `/compact` if you've been going a while."
   - Score 50-69: "Context quality is degraded. Run `/compact` to reclaim quality, or `/token-optimizer` for a full audit."
   - Score below 50: "Context quality is critical. Consider `/clear` with checkpoint, or run `/token-optimizer` for a full audit."
