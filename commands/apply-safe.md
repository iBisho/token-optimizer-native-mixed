---
description: Preview safe savings changes and apply them after approval.
---

# Apply safe savings

Run this Bash block to preview the plan. Keep the command prefix from stderr and the exact `token` from the JSON for the approval step.

```bash
# Resolve measure.py to the NEWEST installed copy across channels so a stale
# plugin-cache copy never shadows a fresh install. find -L follows the
# install.sh symlink under ~/.claude/skills; cd -P resolves it before reading each
# copy's plugin.json for its version. find (not bare globs) never errors under zsh.
MEASURE_PY=""; TO_LAUNCHER=""; _best_ver=""
while IFS= read -r _cand; do
  [ -f "$_cand" ] || continue
  _root="$(cd -P -- "$(dirname -- "$_cand")/../../.." 2>/dev/null && pwd)"
  _ver="$(sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$_root/.claude-plugin/plugin.json" 2>/dev/null | head -1)"
  [ -n "$_ver" ] || _ver="0.0.0"
  if [ -z "$_best_ver" ] || [ "$(printf '%s\n%s\n' "$_ver" "$_best_ver" | sort -t. -k1,1n -k2,2n -k3,3n -k4,4n | tail -n1)" = "$_ver" ]; then
    _best_ver="$_ver"; MEASURE_PY="$_cand"; TO_LAUNCHER="$_root/hooks/python-launcher.sh"
  fi
done <<EOF
$(find -L "$HOME/.claude/skills" "$HOME/.claude/plugins/cache" "$HOME/.claude/token-optimizer" -type f -name measure.py -path '*token-optimizer*/scripts/measure.py' 2>/dev/null)
EOF
if [ -z "$MEASURE_PY" ]; then echo "[Error] measure.py not found. Is Token Optimizer installed?"; exit 1; fi
# python-launcher.sh sits at the plugin root beside skills/. Routing every
# call through it keeps Windows invocations flash-free: bare `python3` is a
# console-subsystem spawn on Windows, while the launcher swaps to the
# GUI-subsystem pythonw.exe. On POSIX the launcher resolves the same python3
# it always did.
[ -f "$TO_LAUNCHER" ] || TO_LAUNCHER=""
if [ -n "$TO_LAUNCHER" ]; then
  TO_CMD=(bash "$TO_LAUNCHER" "$MEASURE_PY")
else
  TO_CMD=(python3 "$MEASURE_PY")
fi
printf 'Command prefix: ' >&2
printf '%q ' "${TO_CMD[@]}" >&2
printf '\n' >&2
"${TO_CMD[@]}" apply-safe --json
```

If the preview fails, show its error and stop. Use the items where `default_selected` is true or absent. If there are no selected changes, say so and stop. Otherwise show the selected changes, their estimated monthly savings rounded to the nearest cent (mark unpriced items), and any plan advice. Ask in chat once: **Apply these changes? Reply yes to approve this plan.** End the turn and wait for the user's reply.

Run the saved command prefix followed by `apply-safe --yes --token '<exact token from the displayed plan>'` only after the user replies yes to that plan. Stop on any other answer. If the command reports the plan changed, obtain a new preview and approval before applying it.

Report the receipt's item results, including any failures. For any receipt ID returned, give the undo command using the same prefix followed by `apply-safe --undo '<receipt_id>'`, with the actual receipt ID. Leave undo for the user to request.
