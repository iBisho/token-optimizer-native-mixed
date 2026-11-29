---
name: token-dashboard
description: Answers what a past session cost ("the Garden session yesterday", a session id) with a priced number, and opens the Token Optimizer dashboard when asked to see it.
---

# Token Optimizer Dashboard

Answers what a session cost from the user's own words, and opens an up-to-date dashboard of context usage, quality, session history and skills. Open the dashboard only when the user asks to see it; a cost question never opens a browser.

## Instructions

1. **Resolve measure.py path** (each Bash call is a fresh shell, so env vars do not persist: the block echoes the resolved values, and every later command must use them verbatim):
```bash
# This plugin's copy; else the newest plugin-cache install, else ~/.claude/skills.
TO_ROOT="${CLAUDE_PLUGIN_ROOT}"; _cfg="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
[ -f "$TO_ROOT/skills/token-optimizer/scripts/measure.py" ] || TO_ROOT="$(ls -d "$_cfg"/plugins/cache/*/token-optimizer/*/ 2>/dev/null | sort -V | tail -n 1)"
[ -f "${TO_ROOT%/}/skills/token-optimizer/scripts/measure.py" ] || TO_ROOT="$(cd -P "$_cfg/skills/token-optimizer/../.." 2>/dev/null && pwd)"
TO_ROOT="${TO_ROOT%/}"; MEASURE_PY="$TO_ROOT/skills/token-optimizer/scripts/measure.py"; TO_LAUNCHER="$TO_ROOT/hooks/python-launcher.sh"
if [ ! -f "$MEASURE_PY" ]; then echo "[Error] measure.py not found. Is Token Optimizer installed?"; exit 1; fi
# Every command goes through the launcher: it runs pythonw.exe on Windows, so no
# console window flashes. Separate Bash calls do not share shell state: copy
# these into every later command (stderr keeps a chained --json stdout clean).
printf 'TO_LAUNCHER=%q\n' "$TO_LAUNCHER" >&2
printf 'MEASURE_PY=%q\n' "$MEASURE_PY" >&2
```

2. **A cost question** ("what did the Garden session yesterday cost?", "how much were my TR sync sessions?", "cost of session <id>"): run this instead of steps 3-4.
```bash
bash "$TO_LAUNCHER" "$MEASURE_PY" session-cost <the user's words> --json
```
   - Pass the user's own words (`garden yesterday`, `tr sync`, an id or its first 8 characters). Names match topic, slug and project, case-insensitively, and all of them must match; `today`, `yesterday` and `YYYY-MM-DD` set the day. Add `--days N` for "this week" (default 30), `--limit N` to list more.
   - Answer from `sessions[]`: date, topic, `cost_usd.total`, the main-thread and subagent split when subagents ran, `cost_usd.on_date` when a day was asked and the session ran over several days, and `partial_reason` when set. Several matches: give `total_cost_usd` and list them, asking which one only when it changes the answer.
   - State `basis` in one line: API list prices, so on a subscription it is what the work would have cost, not a bill.
   - No match: say so, show `closest[]`, and pass on `note` (a session is collected when it ends).
   - Never query trends.db or price tokens yourself: this is the dashboard's own number, read without writing.

3. **Collect and open**:
```bash
# TOKEN_OPTIMIZER_INTERACTIVE=1 marks this as a user-initiated open, so the 20s
# hook budget does not cut off a heavy rebuild on a large history. The user is
# waiting for this open, so it runs unbounded. --user is the argv twin of the
# env var for shells where `VAR=1 cmd` does not parse (Windows).
TOKEN_OPTIMIZER_INTERACTIVE=1 bash "$TO_LAUNCHER" "$MEASURE_PY" collect --quiet --user && \
  TOKEN_OPTIMIZER_INTERACTIVE=1 bash "$TO_LAUNCHER" "$MEASURE_PY" dashboard --user
```

This collects the latest session data into the trends database, regenerates the dashboard HTML using the last selected history window (30 days until changed), and opens it in your default browser. If the user asks for a different window, add `--days N` or `--days all` to the dashboard command; later refreshes retain that choice.

4. **Tell the user** the dashboard is open. Probe the daemon before mentioning any URL:
   - Probe daemon: `bash "$TO_LAUNCHER" "$MEASURE_PY" daemon-status 2>/dev/null`
   - If DAEMON_RUNNING: lead with `URL: http://localhost:24842/token-optimizer` (bookmarkable, auto-updates), then mention the file fallback.
   - If DAEMON_NOT_RUNNING: do not print the `localhost:24842` URL. Tell the user the dashboard opened as a file, and suggest `bash "$TO_LAUNCHER" "$MEASURE_PY" setup-daemon` (macOS and Windows) if they want a bookmarkable URL.
   - File path: never hardcode it. It is install-dependent. Cite the `  Dashboard: ` line from the step-3 output.

Written for and checked on Claude Opus 5.5 and Sonnet 5.5.
