# SessionStart native port (ss_*.go)

`toidx hook run.py hooks/sessionstart_runner.py` answers a SessionStart payload in Go. Order of the
runner, the hand-off model and the equivalence harness are described here; the Python is the
reference (`hooks/sessionstart_runner.py` and everything it calls).

## Runner order (ss_run.go)

1. Read the payload once (cap 1,000,000 bytes). A non-object payload hands off.
2. Consent gate (`checkConsent`): consent false -> only ensure-health runs.
3. One shared 18 s deadline; each step runs with stdout and stderr captured. Stdout feeds one JSON
   envelope (`ss_envelope.go`), stderr goes to `sessionstart_diagnostics.log` (capped at 256 KB).
4. Steps: ensure-health (`ss_eh*.go`), setup-budget observation, quality-cache --force,
   compact-restore --compact (compact starts), clear-compacted (compact and clear starts),
   compact-restore --new-session-only (marks every start), codemap cleanup, codemap hint,
   routing-default.

A step that meets something it cannot reproduce exactly calls `ptQFail("reason")`; the whole hook
then goes to the Python runner with the stdin bytes already read, logged in
`~/.cache/token-optimizer/native-hook/sessionstart-handoffs-<day>.log`. Nothing is printed before
the end, and every earlier write is idempotent in Python, so a late hand-off is safe.

## Hand-offs that remain (temporary fallbacks)

Goal: zero Python. Every row below is a temporary fallback that a later slice should port. The
common case (a healthy install, steady state) never reaches any of them.

| Reason code | Python function it falls into | Triggers when |
|---|---|---|
| `not_ready` | whole `sessionstart_runner.py` | `ssReady` is false and `TOKEN_OPTIMIZER_NATIVE_SESSIONSTART` is not `1` (production default until CI proves equivalence) |
| `payload`, `consent`, `not_local`, `env`, `snap_dir` | whole `sessionstart_runner.py` | payload is not a JSON object; Cowork/cloud homes; unexpected environment or snapshot dir |
| non-ASCII / unusual-type `source`, unusual-type `session_id` | runner + `_sub_compact_restore_new_session` | `source` or `session_id` has a type or spelling the port cannot judge |
| `eh_unported_<key>`, `step_unported_<name>` | `run_ensure_health` block / runner step | a registered block or step is missing (build guard) |
| `daemon_update_refresh` | `_daemon_install_lock`, `_restart_dashboard_daemon`, `_apply_daemon_restart_outcome` | daemon version stamp is stale |
| `daemon_ensure_repair` | `_restart_dashboard_daemon`, `_install_task_scheduler_daemon` | daemon missing or stale |
| `console_flash_task_heal` | `_heal_windows_task_action(stop_first=True, throttle=True)` | scheduled-task action needs repair |
| `keepwarm_plist_present` | keepwarm plist repair | a macOS plist exists (never on this fork) |
| `subagent_cache_force_on`, `subagent_cache_optout_undo` | subagent-cache auto-write and opt-out undo | env opts in, or an opt-out must remove the settings key |
| `vscode_ext_check_due` | VS Code extension check | the daily check is due |
| `structural_ledger_tick_due`, `pristine_baseline_capture` | `structural_ledger.measure_components` tick, baseline capture | the tick is due or no `snapshot_before.json` yet |
| `hook_heal_setup_all_hooks` | `setup_all_hooks` | hooks are not installed |
| `quality_bar_setup_plugin_statusline`, `quality_bar_restore_statusline`, `quality_bar_setup`, `quality_selfheal_setup_quality_bar` | `setup_quality_bar` | the status line is missing or foreign |
| `settings_heal_restore` | settings backup restore (`settings_backup.py`) | a high-water key vanished without a tombstone |
| `hook_heal_sessionend_fossil`, `stale_paths_rewrite`, `malformed_hooks_*` | hook heal, stale-path rewrite, malformed-hook removal | settings.json carries a fossil, stale root or malformed hook entry |
| `routing_*` | `routing_default.py` | the routing target cannot be created, read or replaced, or a ledger line is odd |
| `codemap_*` | `codemap_hint.py` | the index script path is unresolvable |
| `*_unicode`, `*_unsure`, `int_*`, `str_lower_dotted_capital_i` | the Python string or int semantics the port cannot reproduce exactly | exotic non-ASCII or oversized values |
| `trends*`, `checkpoint*`, `quality_*`, `follow*` | quality-cache `--force`, compact-restore, checkpoint credit | odd database or checkpoint state |

Codes ending in `_posix` or `*_other.go` stubs belong to platforms this fork dropped.

## Ported Python quirks

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| `--once-mark` writes the marker on every SessionStart without checking it (resume and compact keep the session id, so a check would suppress the second start) | `_mark_ran_this_session` | `ssCtx.markRan` | The UserPromptSubmit copies read these markers. |
| A `source` that is present but not `"startup"` (including `null`) skips the new-session pointer: the raw value is compared, not `str(...)` | `_sub_compact_restore_new_session` | `ssStepNewSession` | Same decision as Python. |
| `is_compact` is truthy in the Python sense (`"no"`, `[0]`, `2` are all true) | `_is_compact_start` | `ssCtx.isCompactStart` (`pyTruthy`) | Same decision as Python. |
| The envelope event is always `SessionStart`: `_envelope_event` returns the payload's event only when it already equals `SessionStart` | `_envelope_event` | `ssEvent` | A payload with another event name still gets the SessionStart envelope. |
