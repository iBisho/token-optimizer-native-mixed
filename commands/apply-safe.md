---
description: Preview safe savings changes and apply them after approval.
---

# Apply safe savings

Run this Bash block to preview the plan. Keep the command prefix from stderr and the exact `token` from the JSON for the approval step.

```bash
# This plugin's copy; else the newest plugin-cache install, else ~/.claude/skills.
TO_ROOT="${CLAUDE_PLUGIN_ROOT}"; _cfg="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
[ -f "$TO_ROOT/skills/token-optimizer/scripts/measure.py" ] || TO_ROOT="$(ls -d "$_cfg"/plugins/cache/*/token-optimizer/*/ 2>/dev/null | sort -V | tail -n 1)"
[ -f "${TO_ROOT%/}/skills/token-optimizer/scripts/measure.py" ] || TO_ROOT="$(cd -P "$_cfg/skills/token-optimizer/../.." 2>/dev/null && pwd)"
TO_ROOT="${TO_ROOT%/}"; MEASURE_PY="$TO_ROOT/skills/token-optimizer/scripts/measure.py"; TO_LAUNCHER="$TO_ROOT/hooks/python-launcher.sh"
if [ ! -f "$MEASURE_PY" ]; then echo "[Error] measure.py not found. Is Token Optimizer installed?"; exit 1; fi
# The launcher runs pythonw.exe on Windows, so no console window flashes.
TO_CMD=(bash "$TO_LAUNCHER" "$MEASURE_PY")
printf 'Command prefix: ' >&2
printf '%q ' "${TO_CMD[@]}" >&2
printf '\n' >&2
"${TO_CMD[@]}" apply-safe --json
```

If the preview fails, show its error and stop. Use the items where `default_selected` is true or absent. If there are no selected changes, say so and stop. Otherwise show the selected changes, their estimated monthly savings rounded to the nearest cent (mark unpriced items), and any plan advice. Ask in chat once: **Apply these changes? Reply yes to approve this plan.** End the turn and wait for the user's reply.

Run the saved command prefix followed by `apply-safe --yes --token '<exact token from the displayed plan>'` only after the user replies yes to that plan. Stop on any other answer. If the command reports the plan changed, obtain a new preview and approval before applying it.

Report the receipt's item results, including any failures. For any receipt ID returned, give the undo command using the same prefix followed by `apply-safe --undo '<receipt_id>'`, with the actual receipt ID. Leave undo for the user to request.
