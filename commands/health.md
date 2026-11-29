---
description: Checks running Claude Code sessions, finds zombies, and offers a safe cleanup. Use when sessions feel stuck or many are open.
---

# Session Health Check

Run a session health check and help the user manage running sessions safely.

## Steps

1. Run (each Bash call is a fresh shell: keep the command prefix it prints to stderr for the kill-stale steps below):
```bash
# This plugin's copy; else the newest plugin-cache install, else ~/.claude/skills.
TO_ROOT="${CLAUDE_PLUGIN_ROOT}"; _cfg="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
[ -f "$TO_ROOT/skills/token-optimizer/scripts/measure.py" ] || TO_ROOT="$(ls -d "$_cfg"/plugins/cache/*/token-optimizer/*/ 2>/dev/null | sort -V | tail -n 1)"
[ -f "${TO_ROOT%/}/skills/token-optimizer/scripts/measure.py" ] || TO_ROOT="$(cd -P "$_cfg/skills/token-optimizer/../.." 2>/dev/null && pwd)"
TO_ROOT="${TO_ROOT%/}"; MEASURE_PY="$TO_ROOT/skills/token-optimizer/scripts/measure.py"; TO_LAUNCHER="$TO_ROOT/hooks/python-launcher.sh"
if [ ! -f "$MEASURE_PY" ]; then echo "[Error] measure.py not found. Is Token Optimizer installed?"; exit 1; fi
# The launcher runs pythonw.exe on Windows, so no console window flashes.
printf 'Command prefix: bash %q %q\n' "$TO_LAUNCHER" "$MEASURE_PY" >&2
bash "$TO_LAUNCHER" "$MEASURE_PY" health
```

2. Present results clearly. For each session show: PID, elapsed time, version, and flags (STALE >24h, ZOMBIE >48h, OUTDATED, HEADLESS, TERMINAL, DESKTOP, UNVERIFIED, ORPHAN). For an ORPHAN session also show "terminal gone; started <age> ago".

3. If ANY sessions are flagged STALE or ZOMBIE (and are not DESKTOP, UNVERIFIED or ORPHAN), ask the user:
   "I found N session(s) that look stale. Want me to show details so you can decide which to terminate?"

4. **Terminate only with the user's explicit confirmation**, because a session that looks stale may be doing real work:
   - Never auto-kill anything. Ask first and wait for confirmation.
   - HEADLESS sessions might be intentional background processes (cron agents, heartbeat monitors, scheduled tasks). Always warn: "This session is headless, it might be a background agent running on purpose. Are you sure you want to terminate it?"
   - DESKTOP sessions are hosted by another program (the Claude desktop app, an IDE, the SDK, a headless `-p` run or a subcommand such as `mcp`) and UNVERIFIED sessions are processes whose identity could not be read. `kill-stale` never terminates either, because process age alone does not show that a conversation is abandoned. On every platform, a process whose parent chain cannot be fully read, or that has lost its terminal or shell without meeting every ORPHAN condition below, is also UNVERIFIED and is never killed automatically. Only a session attached to a terminal under a shell, tmux/screen or sshd is offered for termination.
   - ORPHAN (macOS and Linux only) is a fourth, explicit class: an interactive session whose terminal died. It needs exact argv, no headless flag or subcommand, no controlling TTY, init (pid 1 or `systemd --user`) as parent, and a binary that is not an Electron app; anything short of that stays UNVERIFIED. A launchd/systemd automation that carries `-p`/`--print` is DESKTOP, not ORPHAN. `kill-stale` never terminates orphans by default: it prints how many there are and the exact command. Only if the user asks to clean them up, preview with `kill-stale --include-orphans --dry-run` (same `--hours` threshold), show the list, get explicit confirmation, then run `kill-stale --include-orphans`. Each orphan is re-verified right before its kill (same pid, same start time, still orphan). Windows has no ORPHAN class. Do not suggest killing them by PID; point the user to the app itself or the operating system's process manager.
   - Let the user pick specific PIDs to terminate, or offer "terminate all ZOMBIE-flagged sessions" as a batch option.
   - Always run a dry-run first to preview what would be terminated, then ask for confirmation before running without `--dry-run`.
   - Dry-run: the command prefix from step 1 followed by `kill-stale --dry-run`.
   - If the user says "kill all" or similar, still show the dry-run preview and confirm. No silent kills.

5. If no stale or zombie sessions found, say: "All sessions look healthy. Your oldest is Xh old."
