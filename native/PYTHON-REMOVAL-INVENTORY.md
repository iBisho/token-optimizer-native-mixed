# Python removal inventory (hooks + everything they call + daemon)

State: 2026-12-04, main at 4493715f plus the uncommitted work of three porting sessions
(`ss_*`, `pc_*`, `pf_*` files; see 1.2). Read-only research: nothing was run except
`scc`, `sg`, `jq`, `duckdb`, `git grep`, `schtasks /Query` and the hand-off logs.

How sure each number is:

- **[v]** checked in the source or on disk.
- **[e]** estimated. Function-level reachability comes from a static call graph built with
  `sg`. Calls are resolved by name: a same-file def wins, and a cross-file name counts only
  when at most 3 files define it and it is not a generic name. Calls through
  `getattr`/string dispatch, module-level calls and `importlib` loads are missed. Common
  names over-connect. Treat these numbers as an order of magnitude, not a list to delete by.
- **[u]** could not be checked.

Python in scope: 235 files and 139,573 lines under `hooks/` and `skills/` (scc). That
includes 78,826 lines in `_measure/` and 63,462 in the `measure` facade (measure.py plus its
13 DOMAIN modules). Tests are a separate 144,894 lines (`tests/`, `native/tests/`,
`scripts/`). **[v]**

---

## 0. Three structural blockers (before any per-hook work)

These apply to every hook, the native ones included. **[v]**

1. **toidx needs a Python interpreter record to run at all.**
   - `hook.go:770` `runHook` calls `hookInterpreter()` (`hook.go:86`). It reads
     `~/.cache/token-optimizer/native-hook/python-<sha>.txt`, which `hooks/run.py` writes.
   - With no record, toidx exits 75 and `hooks/python-launcher.sh:629-643` falls through to
     Python discovery. Every hooks.json command is `bash python-launcher.sh run.py <script>`.
   - The "medium" plans in `hook.go` (consent backfill rewriting `config.json`, a
     `TOKEN_OPTIMIZER_RUNTIME` override, an unusual `CLAUDE_CONFIG_DIR`) run `python run.py`.
2. **The binary is installed by Python.**
   - `native/bin/toidx.exe` is gitignored. `_measure/native_index.py:132`
     `_install_hook_copy` copies the release binary there and writes `.digest`.
   - `skills/token-optimizer/scripts/toidx_fetch.py` (88 lines) downloads it, started from
     `native_index.py:117`.
   - With no Python, nothing installs or updates toidx.
3. **The pins make Python deletion self-defeating.**
   - `posttool.go:459` `pinsMatch` returns false when `measure.py` is missing (line 460) or
     when any pinned Python file's git blob id differs (line 465).
   - Every native hook then hands off to Python.
   - 90 distinct Python files are pinned: `posttool.go` 64, `ups_pins.go` 31,
     `prr_hook.go` 30, `rg_guard.go` 9, `ss_pins.go` 8, `ch_hint.go` 7, `st_run.go` 7,
     `pf_run.go` 3, `pc_run.go` 1 (shared lists overlap).
   - The Python hand-off spawns (`spawnWaitFed` in `rgPython`, `rg_handoff.go:114`, and in
     `posttool.go`, `prr_hook.go:161`, `ups_run.go:71`) must be removed in the same change
     that deletes the Python.

---

## 1. Hook entries (hooks/hooks.json)

Every command is `bash hooks/python-launcher.sh hooks/run.py <target> <args>`. toidx is
tried first on Windows (`python-launcher.sh:629`).

### 1.1 Table

| # | Event (matcher) | hooks.json line | Python target + args | Go now | After ss/pc/pf sessions |
|---|---|---|---|---|---|
| 1 | PreToolUse (`Read`) | 12 | `skills/token-optimizer/scripts/read_cache.py --quiet` | **mixed**: `prr_*.go` (`prr_hook.go:136`) | mixed (unchanged) |
| 2 | PreToolUse (`Agent\|Task`, async) | 22 | `measure.py checkpoint-trigger --milestone pre-fanout --quiet` | front door only | **mixed** (`pf_run.go`, `pf_cold.go`; log `fanout-handoffs-*`) |
| 3 | PreToolUse (`mcp__.*`) | 33 | `refetch_guard.py --quiet` | **mixed**: `rg_guard.go` | mixed |
| 4 | PreCompact | 44 | `measure.py dynamic-compact-instructions --quiet` | front door only | **mixed** (`pc_run.go` "dynamic"; log `compact-handoffs-*`) |
| 5 | PreCompact (async) | 53 | `measure.py compact-capture --trigger auto --quiet` | front door only | **mixed** (`pc_run.go` "capture") |
| 6 | PreCompact | 63 | `read_cache.py --clear --quiet` | front door only | **mixed** (`pc_clear.go`) |
| 7 | SessionStart | 74 | `hooks/sessionstart_runner.py` | front door only | **mixed** (`ss_run.go`, `ss_eh*.go`, `ss_envelope.go`, `ss_config.go`; log `sessionstart-handoffs-*`) |
| 8 | SubagentStart | 85 | `codemap_hint.py` | **mixed**: `ch_hint.go` | mixed |
| 9 | Stop | 96 | `hooks/stop_runner.py` | **mixed**: `st_run.go`, **always spawns a detached Python worker** (2.3) | unchanged |
| 10 | SessionEnd | 107 | `hooks/stop_runner.py` | as Stop | unchanged |
| 11 | StopFailure | 118 | `measure.py compact-capture --trigger stop-failure --quiet` | front door only | **mixed** (`pc_run.go` "capture") |
| 12 | UserPromptSubmit | 129 | `hooks/userpromptsubmit_runner.py` | **mixed**: `ups_*.go` | mixed |
| 13 | PostToolUse (`Bash\|PowerShell\|Read\|Glob\|Grep\|Agent\|Edit\|Write\|MultiEdit\|NotebookEdit\|mcp__.*`) | 141 | `hooks/posttooluse_runner.py` | **mixed**, ~97% native (2.1) | unchanged |
| 14 | PostToolUseFailure (`Bash\|PowerShell`) | 153 | `hooks/posttooluse_runner.py` | native (thrash guard) | unchanged |
| 15 | PostCompact | 164 | `measure.py quality-cache --force --quiet` | front door only | **mixed** (`pc_post.go`) |
| 16 | CwdChanged | 175 | `read_cache.py --clear --quiet` | front door only | **mixed** (`pc_clear.go`) |
| 17 | `"modules"` (line 3) | 2-4 | `../desktop/token-optimizer-desktop/hooks/register.tsx` | **not a hook command**: a Claude desktop-app mod that runs `python measure.py ...` itself (2.6) | unchanged, not covered by any session |

- "front door only" means toidx runs `run.py`'s checks and then starts exactly one Python
  (`module_runner.py`, `hook.go:711`).
- "mixed" means the common case is answered in Go and the rest is handed to the Python hook
  with the stdin bytes already read.

### 1.2 The three in-flight sessions

Files present in the worktree, not reviewed in depth. **[v] for presence, [u] for coverage**

- **ss** (`ss_run.go`, `ss_eh.go`, `ss_config.go`, `ss_envelope.go`, `ss_pins.go`, tests):
  - The runner order is ensure-health, setup-budget observation, quality-cache --force,
    compact-restore --compact, read_cache --clear-compacted,
    compact-restore --new-session-only, codemap cleanup, codemap hint, routing-default.
  - ensure-health is split into about 30 blocks (`ss_eh.go:24-45`). Any block that is not
    registered hands off.
  - Expect daemon-related blocks (`daemon_update`, `daemon_ensure`), `hook_heal`,
    `dashboard_stale` (spawns a detached Python `measure.py dashboard`) and the compact-restore
    paths (`continuity.compact_restore`, 275 lines) to remain Python at first. [e]
- **pc** (`pc_run.go`, `pc_post.go`, `pc_clear.go`, tests): covers rows 4, 5, 6, 11, 15
  and 16. `dynamic_compact_instructions` is `continuity.py:4044-4246`.
- **pf** (`pf_run.go`, `pf_cold.go`, tests): `continuity.checkpoint_trigger`
  (`continuity.py:3759`) over the compact_capture engine already in Go.

After all three land, no hook command is "front door only" any more. All 16 commands are
"mixed". What remains is the hand-off tails (2), the detached Python children (2.3, 2.4,
2.5), the desktop mod (2.6) and the 3 blockers in section 0.

---

## 2. Every Python hand-off and spawn site in native/toidx

Log file: `~/.cache/token-optimizer/native-hook/<kind>-handoffs-YYYY-MM-DD.log`, one line
per hand-off ("HH:MM:SS reason"), kept 30 days.

Only one day of logs exists, 2026-12-04 from 05:03 to 05:52 local time; the native ports
were installed this morning. Rates are hand-offs divided by tool calls of the same kind in
the same window, counted from the 156 transcripts touched in the last 8 h (subagents
included). They are first-day estimates. **[e]**

### 2.1 PostToolUse / PostToolUseFailure (kind `posttool`)

Recording is in `posttool.go:108-115`. Reasons are set with `ptHandOff` and
`ptHandOffReason`.

| Site | Reason | Falls into (Python) |
|---|---|---|
| `posttool.go:108` | `stdin` (over 1 MiB or no EOF) | `posttooluse_runner.main` |
| `posttool.go:110` | `pins` | whole runner |
| `pt_run.go:101,119,408` | `payload` | runner |
| `pt_run.go:106` | `not_local` (cloud, Cowork) | runner |
| `pt_run.go:144,156,167,184` | `bash`, `archive`, `intel`, `edit` | per-handler plan failure |
| `pt_run.go:179,202` | `snap_dir` | runner |
| `pt_run.go:208`, `pt_archive_big.go:218` | redaction status (`ptRedactStatusWhy`) | `credential_patterns` custom patterns |
| `pt_run.go:403` | `switch_off` | runner |
| `pt_quality_tick.go:68` | **`quality_due_margin`**: throttle marker 105-120 s old | `quality_cache_gate.main` → `quality_archive.quality_cache` (`quality_archive.py:5188`, 407 lines) |
| `pt_quality_tick.go:63,73,86` | `quality_due_<why>`, `quality_due_env`, `quality_due_plan` (`ptQFail` in 30 `pt_quality_*.go` files, about 290 sites) | `quality_cache`, `_daemon_midsession_pulse` (`daemon.py:6082`), `trends.evaluate_cohort_tripwire` (`trends.py:2149`) |
| `pt_archive.go:54` | `expand_recovery` | `archive_result.main` + `recovery_output` |
| `pt_archive.go:213` | `mcp_cap` | `archive_result` MCP path |
| `pt_archive_big.go:242` | `archive_5mb` | `archive_result` |
| `pt_bash.go:381,392,421,442` | `bash_holdout`, `bash_large_output_env`, `bash_compress`, `bash_gate` | `bash_compress_hook.main`, `bash_compress.compress` |
| `pt_bash_gates.go:442,465,496` | `bash_unicode`, `bash_cmd_filters`, `bash_eff_shadow` | `bash_compress_hook`, `command_filters` |
| `pt_cat.go:456` | `bash_cat_compaction` | `pipe_file_compress` |
| `pt_detect.go:132` | `bash_pipe_in_token` | `pipeline_analyzer` |
| `pt_invalidate.go:52,86,105,110` | `edit_path`, `edit_refresh`, `edit_first_read_marker` | `read_cache.handle_invalidate` (`read_cache.py:2124`) |
| `pt_mcp.go:92,113` | `mcp_exempt_config`, `mcp_live_state_config` | `archive_result` MCP config |

**Observed:** 21 hand-offs from 05:24:45 to 05:52:11, all `quality_due_margin`, against 762
matching tool calls. That is about **2.8%** of PostToolUse calls. **[e]**

### 2.2 PreToolUse:Read (kind `preread`)

Recording is in `prr_hook.go:150-159`. The plan in `prr_plan.go` uses `prrNo(...)` at
`prr_plan.go:593-1173`.

| Site | Reason | Falls into |
|---|---|---|
| `prr_hook.go:150,152,154` | `stdin`, `stdin_big`, `pins` | `read_cache.main` (`read_cache.py:2351`) |
| `prr_plan.go:765` | **`hint_pending`**: an uncredited `hint_serves` row under 4 h old (query at `prr_plan.go:409`) | `session_store.claim_hint_follow` (`session_store.py:923`) inside `read_cache.handle_read` (`read_cache.py:1335`) |
| `prr_plan.go:775` | **`compaction`**: a new compact boundary in the transcript | `read_cache._scan_for_compaction` (`read_cache.py:502`), then the reset path at `read_cache.py:1483-1499` |
| `prr_plan.go:778` | `compact_scan` | same |
| `prr_plan.go:659` | `path` | `handle_read` |
| `prr_plan.go:762` | `store_view` | `session_store` |
| `prr_plan.go:728` | `codemap_pending` | `codemap_reread.note_read` |
| `prr_shadow.go:90,110` | `first_read_structure`, `first_read_active` | `structure_map` + `_measure/periphery_exposure` shadow measurement |
| `prr_plan.go:883,893,1086,1095,1117,1169,1173` | `big_noncode`, `structure_support`, `structure_parse`, `codemap_outline`, `structure_beta` | **every deny path**: `structure_map.py` (2,858 lines; Python `ast`), `structure_map_ts.py` (676), `delta_serve.py`, `codemap_reread.py`, `big_noncode_read.py` |
| `prr_plan.go:868,942,1008,1018,1044`, `prr_shadow.go:114-124` | `redact` | `credential_patterns` |
| `prr_savings.go:193,198` | `savings_model`, `savings_price` | `_measure/pricing` |
| other `prrNo` sites | `not_local`, `snap_dir`, `config`, `mode`, `payload`, `tool_name`, `pressure`, `tool_input`, `session_id`, `range`, `suffix`, `contextignore`, `transcript`, `flag`, `stat`, `entry_shape`, `read`, `cached_shape` | `handle_read` |

**Observed:** 228 hand-offs (176 `hint_pending`, 47 `compaction`, 2 `path`,
2 `first_read_structure`, 1 `store_view`) against 400 Read calls from 05:03 to 05:51. That
is about **57%** of Reads; `hint_pending` alone is 44%.

`hint_pending` is a sticky state. Once any hint is served, every Read for up to 4 h goes to
Python until that hint is credited. Porting `claim_hint_follow` (one savings row plus one
UPDATE) is the cheapest large win. **[e]**

### 2.3 Stop / SessionEnd (kind `stop`)

| Site | Reason / action | Falls into |
|---|---|---|
| `st_run.go:110,114,121,123` | `switch_off`, `no_stdin`, `stdin`, `pins` | `hooks/stop_runner.main` |
| `st_run.go:136,179,199` | `payload` | runner |
| `st_run.go:174` | `not_local` | runner (cloud runs the flush inline) |
| `st_run.go:185,189` | `claude_home`, `snap_dir` | runner |
| `st_run.go:208` | `stop_identity` (no string session_id/transcript_path) | runner (infers the transcript) |
| `st_run.go:224` | `measure_path` | runner |
| `st_run.go:252` | `status_json` | `_record_hook_status` |
| `st_run.go:274,280` | `capture_<why>`, `capture_env` | `continuity.compact_capture` (`continuity.py:723`) |
| **`st_run.go:227`** (spawn via `st_spawn_windows.go:41`) | **every native Stop and SessionEnd** starts `pythonw measure.py session-end-flush-worker ...` detached | `keepwarm_safety.run_flush_worker` (`keepwarm_safety.py:765`) → `lifecycle._run_session_end_flush_worker` (`lifecycle.py:157-299`) |

What the worker runs (throttled to one per 2 min by `_session_refresh_due`; the throttle
check itself needs the Python start):

- `collect_sessions` (`sessions.py:2223`, 481 lines, writes **trends.db**)
- `generate_standalone_dashboard` (`dashboard.py:1294`, 385 lines; pulls in savings,
  cache_policy, audit, trends and detectors)
- `_flush_capture_checkpoint`
- `_cleanup_quality_cache`, `archive_result.cleanup_old_archives`,
  `reclaim_orphaned_plugin_data_dirs`, `_rotate_checkpoint_events`, `_prune_trends_db`
- `_run_post_flush_extensions`, which **execs a user Python file**
  `<config>/extensions/post_flush.py` (`lifecycle.py:302-464`)
- keep-warm arming, POSIX only (inert on Windows)

**Observed:** 1 `stop` hand-off (`capture_cold_quality_cache...`). The detached worker starts
on every Stop no matter what; it is not logged. **[v]**

### 2.4 Other detached Python started by toidx

| Site | Command | Falls into | Frequency |
|---|---|---|---|
| `pt_quality_daemon_windows.go:250-261` | `pythonw measure.py daemon-revive` | `cli.py:1210` → `daemon._ensure_dashboard_daemon(force=True)` (`daemon.py:5871`, 157 lines) | only when port 24842 does not answer `/__to_ping`; throttled to one per 60 s probe and one per 300 s revive. [v] Rare. [e] |
| `ch_hint.go:23` (comment) | missing/incomplete code-map index: the hook hands off (`index_build`, `ch_hint.go:191`), then Python `codemap_hint` starts `codemap.py refresh` | `codemap.py` + `codemap_index.py` (745) + `structure_map.py` | hint is off by default (`TOKEN_OPTIMIZER_CODEMAP_HINT`/`v5_codemap_hint`); no `codemap-handoffs` log exists today. [v] |

### 2.5 Guard, codemap, prompt, and the in-flight kinds

- **guard** (`rg_guard.go:147-647`, reasons such as `debug`, `payload`, `not_local`,
  `snap_dir`, `long_path`, `manifest_*`, `timestamp`, `tool_use_id`, `tokens_est`, `cost`,
  `expand_path`, `reset_marker`, `window_env`, `entry_*`):
  - All fall into `refetch_guard.refetch_guard` (250 lines).
  - **0** hand-offs logged against 60 MCP calls since 05:00. [e]
- **codemap** (`ch_hint.go:107-442`, reasons such as `payload`, `not_local`, `flags`,
  `snap_dir`, `index_build`, `cwd`, `home`, `probe`, `index_*`, `script_path`):
  - Falls into `codemap_hint.main` (294 lines). 0 logged.
- **prompt** (`ups_run.go:62-217`; `ptQFail` reasons in `ups_cold.go`, 8 sites;
  `ups_continuity.go`, 29; `ups_quality.go`, 9; `ups_text.go`, 6; `ups_hint.go`, 5;
  `ups_envelope.go`, 2). Falls into `hooks/userpromptsubmit_runner.main`.
  - **Observed:** 17 hand-offs against about 34 user prompts in 05:03-05:37, about **50%**
    (the prompt count is approximate).
  - `resume_request` (6) → `ups_continuity.go:216` → the lean-resume path
    (`lean_resume_carry.py`, 745 lines; `continuity._continuity_prompt_hint`,
    `continuity.py:2909`, 332 lines).
  - `quality_cache_missing` (5) → `ups_quality.go:64` → `quality_cache` bootstrap.
  - `transcript_path ... does not resolve` (4) → `ups_quality.go:55-59`.
  - `str.casefold() of non-ASCII` (2) → `ups_text.go:39`.
  - Also Python: cold-guard warn/hold (`ups_cold.go:225`, `cold_guard.py` 777), harness
    hosts (`ensure-health`, `quality-cache --force`, `compact-restore`) and
    `TOKEN_OPTIMIZER_VERBOSITY_STEER=1` (`run_verbosity_steer`, `quality_archive.py:6559`).
- **sessionstart, compact, fanout:** new logs from the in-flight sessions, no data yet.

### 2.6 Python started by things that are not hooks.json commands

- **Desktop mod** (`desktop/token-optimizer-desktop/hooks/data.ts`, `register.tsx`; 2,102
  lines TS). It runs `python measure.py` (through `module_runner`) for:
  - `status-bar --session S --json` (after each turn, and every 60 s; `data.ts:296-403`)
  - `mod-action` (`data.ts:631,642`)
  - `keepwarm-decide headless` (`register.tsx:735`)
  - `DASHBOARD_ARGS` (`register.tsx:838`)
  - `compact-capture` / resume (`register.tsx:899`)
  - `status-bar` in turn spawns a detached `status-bar --sync` (`dashboard.py:2808`).
  - Whether this mod is active in this install was not checked. **[u]**
- **Model-facing commands written into tool output** (the model runs them through Bash):
  - `python3 measure.py expand <id>`: archive recovery pointers from Go and Python; the
    token cost is modelled in `pt_mcp.go:406` and recognized in `pt_recovery.go:245`.
  - `python codemap.py outline <file>`: built in `ch_hint.go:445-447`.
  - Removing Python means changing these strings, and so the outputs the golden tests
    compare.
- **statusLine:** `node .../skills/token-optimizer/scripts/statusline.js`, no Python
  (`statusline.js:14`). It reads `status-bar/` and quality-cache files that Python
  (`status-bar`) and the native quality tick write. **[v]**

---

## 3. Transitive closure of the Python that hooks can still reach

### 3.1 Module level

At import level the code is effectively one component. **[v]**

- Any `import measure` (`measure.py:164-165`, `_measure/_compat.py:33-54`) eagerly loads all
  13 DOMAIN modules: runtime, pricing, audit, dashboard, lifecycle, sessions, trends,
  cache_policy, daemon, quality_archive, continuity, savings and cli (`_measure/__init__.py:4-12`).
  UPS defers 5 of them.
- Hot hook modules import measure lazily inside functions:
  - `read_cache.py:892,1922`
  - `bash_compress.py:2345`
  - `quality_cache_gate.py:245`
  - `lean_resume_carry.py:29`
  - `cost_per_message_trend`, `quality_continuity`, `structural`
- Static import closure (sg + duckdb), all imports including lazy ones:
  - each runner reaches 205-208 of 235 files (about 125k lines);
  - with the edges into `measure.py` cut: read_cache 127 files / 52.8k lines, posttool 138 /
    57.8k, sessionstart 130 / 54.6k, refetch_guard 42 / 23.3k, UPS 23 / 8.9k, stop 20 / 7.5k,
    codemap_hint 11 / 6.5k, run.py 5 / 2.5k. **[e]**

### 3.2 Function level

Lines of top-level function bodies reached from each root. **[e]**

| Root | Fns | Fn-lines |
|---|---|---|
| SessionStart runner (incl. ensure-health, compact-restore, quality-cache) | 1,955 | 58.2k |
| UPS runner | 1,686 | 51.2k |
| PostToolUse runner (+ handlers, quality tick) | 1,507 | 41.0k |
| Stop runner (+ flush worker, compact-capture) | 1,471 | 40.7k |
| `session-end-flush-worker` alone | 1,443 | 40.1k |
| `measure.py dashboard` (daemon regen) | 1,398 | 38.9k |
| `daemon-revive` | 1,280 | 37.2k |
| read_cache.py | 1,107 | 28.0k |
| quality-cache (PostCompact) | 932 | 24.1k |
| refetch_guard | 931 | 22.3k |
| checkpoint-trigger / compact-capture / dynamic-compact | 765-817 | 18.6-20.2k |
| `measure.py collect` | 783 | 19.0k |
| codemap_hint | 64 | 1.1k |
| module_runner | 47 | 1.0k |

- Union of everything a hook or a hook-spawned worker reaches: **≈72k function-lines**.
- Reached only by the daemon's children: ≈1.5k.
- Reached by neither: ≈37k function-lines (1,156 functions). That is mostly CLI and skill
  subcommands in `cli.py` (4.0k unreached), cache_policy, audit, quality_archive, savings,
  daemon install paths (launchd/systemd) and the Cowork/cloud code.
- The per-file split and the queries that produce it (`fn.sql`, `graph.sql`) are in the
  research session's temporary scratchpad
  `C:\Users\vbassov\AppData\Local\Temp\claude\s\200342827395\scratchpad\`. They are not
  durable; rebuild them from `sg` output if needed.

### 3.3 Must port (hook-reachable, not yet in Go)

Grouped by package. Line counts are whole files (scc). **[v]**

| Group | Files (lines) | Status in Go |
|---|---|---|
| Runners + launcher | `run.py` 823, `module_runner.py` 509, `posttooluse_runner.py` 1,101, `userpromptsubmit_runner.py` 757, `sessionstart_runner.py` 678, `stop_runner.py` 383 (4,251) + `python-launcher.sh` 847 | runners ported or in flight; run.py/launcher/interpreter record are blocker 0.1 |
| Compression family (23 files, 14,488) | `bash_compress*`, `command_*`, `pipe_file_compress`, `build_output_compress`, `builtin_tool_compress`, `go_cargo_test_compress`, `large_output_policy`, `pipeline_analyzer`, `post_run_classify`, `emit_safety_gate`, `visibility_rule`, `thrash_guard`, `archive_result`, `archive_verify`, `recovery_output`, `context_intel`, `quality_cache_gate`, `hook_*` | largely ported (`pt_compress_*`, `pt_bash*`, `pt_archive*`, `pt_mcp`); hand-off tails in 2.1 |
| Read-cache family (13 files, 6,037) | `read_cache`, `delta_diff`, `delta_serve`, `big_noncode_read`, `codemap_reread`, `codemap_ledger`, `reset_epoch`, `session_store`, `session_store_guard`, `compact_markers`, `context_pressure`, `token_estimate`, `compression_log` | allow paths native; deny paths, hint credit and compaction reset are Python |
| Structure / code map (6 files, 4,928) | `structure_map.py` 2,858 (Python `ast`), `structure_map_ts.py` 676, `codemap.py` 302, `codemap_index.py` 745, `codemap_hint.py` 294, `outline.py` 53 | hint native; outlines and the index builder are Python, and **Go has no Python AST** (needs a hand-written parser or tree-sitter; the Go golden tests must match Python `ast` exactly) |
| Guard (2 files, 486) | `refetch_guard`, `refetch_fingerprint` | native, 0 hand-offs seen |
| Hook infra (13 files, 5,511) | `hook_io`, `hook_runtime`, `plugin_env`, `runtime_env`, `spawn_utils`, `atomic_io`, `utf8_io`, `credential_patterns` (1,498), `credential_url_patterns`, `hook_provenance` (867), `checkpoint_state`, `process_identity`, `toidx_fetch` | mostly mirrored (`redact*.go`, `pt_env.go`, `pt_lease.go`); custom redaction pattern files hand off |
| Measure facade, hook paths | `continuity.py` 4,590 (compact_capture, compact_restore, checkpoint_trigger, dynamic_compact_instructions, prompt hint), `quality_archive.py` 6,814 (quality_cache, verbosity steer), `lifecycle.py` 5,517 (run_ensure_health 732 lines, flush worker, dispatch), `daemon.py` 6,815 (ensure/revive/pulse/install), `trends.py` 2,258, `sessions.py` 2,877 (collect), `dashboard.py` 3,345, `savings.py` 7,151, `cache_policy.py` 6,330, `audit.py` 5,807, `pricing.py` 1,454, `runtime.py` 1,022, `cli.py` 2,281 (only the branches above), `keepwarm_safety.py` 847, `cold_guard.py` 777, `lean_resume_carry.py` 745, `detectors/` 1,730 | compact_capture engine, quality_cache, prompt hint, daemon pulse: native. Not native: compact_restore, dynamic instructions (pc), ensure-health (ss), **collect + dashboard (flush worker)**, daemon ensure/install, lean resume, verbosity steer |

### 3.4 Not hook-reachable

Inert on this Windows-only fork, or reached only from skills/CLI. **[e]**

- **POSIX/cloud/Cowork, inert on Windows:**
  - `cloud_kit.py` 1,003, `cowork_install.py` 375, `cowork_doctor.py` 269,
    `_measure/keepwarm_linux.py` 121, `process_identity.py` 83 (POSIX parent stamp);
  - keep-warm arming in `keepwarm_safety` (POSIX only), launchd/systemd branches in
    `daemon.py`.
  - These need no port.
- **Reached only via skills/commands:** see 5.2.

---

## 4. The daemon

**Process.** The scheduled task `TokenOptimizerDashboard` (logon trigger, InteractiveToken)
runs:

```
...\uv\python\cpython-3.15-windows-x86_64-none\pythonw.exe
"...\plugins\data\token-optimizer-token-optimizer-native-mixed\data\dashboard-server.py"
```

**[v]** (`schtasks /Query /XML`)

- `dashboard-server.py` (990 lines, stdlib only: `http.server`, `socketserver`,
  `subprocess`, `threading`, `hmac`, `json`) is **generated** by
  `daemon._generate_daemon_script` (`daemon.py:2448-3476`, a 1,029-line template).
- The task XML is built around `daemon.py:3542`.
- **The HTTP server is the daemon process itself** (`ThreadingHTTPServer.serve_forever`,
  line 986 of the generated file).
- It imports no plugin modules. All work is done by `python measure.py` children.

| Endpoint / path | Child command | Python reached |
|---|---|---|
| GET dashboard (stale > fresh window) | `measure.py dashboard --quiet` (background, `dashboard-server.py:568`) | `generate_standalone_dashboard` (≈38.9k fn-lines [e]) |
| POST `api/regenerate` | `measure.py collect --quiet`, then `measure.py dashboard --quiet --force [--days N]` (`:740-748`) | `collect_sessions` (trends.db) + dashboard |
| POST `api/v5/...` toggles | `measure.py v5 <action> <name> --json` (`:646`) | feature flags in config |
| POST `api/skill/*`, `api/mcp/*` | `measure.py api-manage <endpoint> <name>` (`:692`) | skill archive/restore, MCP enable/disable (rewrites settings) |
| POST `api/session-turns` | `measure.py conversation <stem> --json` (`:796`) | per-turn rows (`parse_session_turns`) |
| GET `api/token`, `__to_ping`, OPTIONS | in-process | none |

**Who keeps the daemon alive.**

- ensure-health → `_ensure_health_daemon_revive_first` (`lifecycle.py:5489`) and
  `_ensure_dashboard_daemon` (`daemon.py:5871`): installs or updates the task, rewrites
  `dashboard-server.py` when the version changes, restarts it.
- The PostToolUse quality tick: native pulse (`pt_quality_daemon_windows.go`) → Python
  `daemon-revive`.
- `measure.py setup-daemon` (`daemon.py:5349`), run by the user or a skill.

**statusLine.** `node statusline.js`, no Python (see 2.6).

**Sizing.**

| Part | Lines |
|---|---|
| Server | ≈1k (generated) + 1.0k template |
| Install / ensure / revive / sweep (Windows-relevant) | ≈3-4k of `daemon.py`'s 6,815 [e] |
| Regen children (`dashboard`, `collect`, `conversation`, `v5`, `api-manage`) | ≈40k fn-lines [e] |

The regen children are the same code as the Stop flush worker (2.3). Porting "dashboard +
collect" once serves both.

**Native counterparts already in place.** All are used *by* Python during a regen, none
replace it. Verified equal in CI equivalence scripts; speed on this machine not measured.
**[v]/[u]**

- `toidx compute` (`compute.go`, `session.go`, `turns.go`, `counted.go`, `product.go`,
  `compute_cache.go`): ports of `_parse_session_jsonl`, `parse_session_turns`,
  `counted_subagents.walk`/`index_results`, `transcript_product.scan`.
- `toidx -cache` projections (`main.go`, `detect.go`): turns, session, product, nudge,
  detect.
- `toidx procs` (`procs_windows.go`), which replaces the three PowerShell calls in
  `daemon._native_procs_csv`.
- Together: 18 files, 4,817 lines of Go.
- Python still does pricing-card resolution, the time-zone table, topic extraction, every
  aggregate, all trends.db writes and the HTML render (`native/README.md` §2).

---

## 5. What else depends on Python, and what deletion would cut

### 5.1 Unreached by hooks and the daemon

Candidates, verify by grep before deleting. **[e]**

| File | Lines | Who uses it | Deleting cuts |
|---|---|---|---|
| `benchmark.py` | 1,763 | `BENCHMARK.md`, tests (12 refs) | benchmark tooling |
| `structure_replay.py` | 1,556 | tests | structure-map replay eval |
| `install_reconcile.py` | 945 | 1 py ref, 8 tests | install reconcile CLI |
| `compression_backfill.py` | 569 | tests | backfill CLI |
| `_tomli.py`, `_measure/_vendor/` | 916 + 102 | Python < 3.11 only | nothing on 3.11+ |
| `cowork_install.py`, `cowork_doctor.py`, `cloud_kit.py` | 1,647 | Cowork/cloud | nothing on this Windows fork (memory: Linux/macOS/cloud dropped) |
| `tool_search_diagnostic.py`, `bash_hook.py`, `outline.py`, `heal_report.py` | ≈280 | CLI/tests | small CLIs |
| `detectors/*` | 1,730 | dashboard/audit through a registry (**static graph misses it**) | waste findings on the dashboard: **keep** |

### 5.2 Python that skills, commands and the CLI need

**Deleting it cuts features.** **[v]**

- **Commands** (`commands/*.md`, run as `bash python-launcher.sh measure.py ...`):
  - `/token-optimizer:quick` → `quick --json`
  - `/health` → `health`
  - `/next` → `next`
  - `/apply-safe` → `apply-safe` CLI branch (`_measure/apply_safe.py` 508)
  - `/pilot-report` → `pilot-report` (`_measure/pilot_report.py` 498)
- **Skills** (`SKILL.md` plus `references/*.md`) call about 45 distinct `measure.py`
  subcommands. Among them: trends, dashboard, collect, v5, snapshot, report, quality,
  compact-advice, compare, savings, recommendations, coach, setup-daemon,
  setup-quality-bar, setup-smart-compact, setup-hook, check-hook, expand, list-checkpoints,
  jsonl-trim/inspect/dedup, attention-score/optimize, memory-review, git-context,
  read-cache-stats/clear, compression-stats, deterministic-candidates, inject-routing,
  plugin-cleanup and mod-action.
- **Skill scripts:**
  - `skills/fleet-auditor/scripts/fleet.py` 3,057 + `shared.py` + `fleet_base.py`
    (fleet-auditor skill)
  - `skills/resume-checkpoint/scripts/pull_checkpoint.py` 188 (resume-checkpoint skill)
- **Desktop mod** (2.6): status-bar, mod-action, keepwarm-decide, dashboard,
  compact-capture.
- **Model-facing:** `measure.py expand` (archive recovery; the hooks' compression is only
  safe because this pointer works: `emit_safety_gate.py:9`) and `codemap.py outline`.
- **Price refresh:** `scripts/refresh_prices.py` (CI `refresh-prices.yml`) writes
  `prices.json`, which both Go and Python read.
- **Tests and CI oracle:**
  - `native/tests/hook_equivalence*.py` (11 scripts) and `*_equivalence.py` run Python as
    the reference for every Go port.
  - The Go golden fixtures (`native/toidx/testdata/`) were recorded from Python.
  - `tests/` (519 files) and `tests.yml` test the Python.
  - **Deleting Python removes the oracle.** Freeze the golden fixtures first, then drop
    `hook_equivalence*` from CI.

**Consequence.** Because the measure facade loads all 13 DOMAIN modules, no DOMAIN module
can be deleted while any command, skill, the desktop mod or the `expand` pointer still runs
`measure.py`. Under the chosen scope (hooks + their callees + daemon), the honest deletion
yield is:

- the runners, launcher and run.py (≈5.1k);
- the hook-only top-level modules no measure path imports;
- the cloud/Cowork code.

**Check importers first**, because measure imports `archive_result`, `structure_map`
(`cli.py`), `session_store`, `read_cache` (`trends.py`), `hook_io`, `hook_runtime`,
`spawn_utils` and `utf8_io`. Everything else stays until the skills and commands are ported
or dropped, and that is a separate decision for the user.

---

## 6. Proposed porting plan

Sizes count the Python to reproduce: S < 1k lines, M 1-5k, L 5-15k, XL > 15k. **[e]**

| WP | Content | Python reached | Size | Depends on | Go prefix | Parallel-safe |
|---|---|---|---|---|---|---|
| **A1** | PostToolUse `quality_due_margin`: decide the 105-120 s band exactly (re-check after the margin or reproduce Python's later check) | `quality_cache_gate` | S | - | `pt_quality_tick.go` only | yes |
| **A2** | PreRead `hint_pending` (`claim_hint_follow` + savings row) and `compaction` reset; `first_read_structure` shadow | `session_store.py:923`, `read_cache.py:502,1483-1499` | S-M | - | `prr_hint*.go`, `prr_compact*.go` | yes |
| **A3** | UPS tails: lean resume request, quality-cache bootstrap (2 s lease), unresolvable transcript_path, casefold of non-ASCII, cold-guard warn/hold, verbosity steer | `lean_resume_carry` 745, `continuity` hint/resume parts, `cold_guard` 777, `quality_archive.run_verbosity_steer` | M | engine from posttool | `ups_resume*.go`, `ups_boot*.go`, `ups_cold*.go` | yes |
| **A4** | Stop `capture_*` tails (cold quality cache) | `continuity.compact_capture` | S | - | `st_capture*.go` | yes |
| **B** | **Front door without Python.** hooks.json calls toidx directly (or a launcher with no Python discovery). Drop `hookInterpreter`. Port run.py's medium cases (consent backfill into `config.json`, runtime override). Ship or self-install the binary: replace `toidx_fetch.py` + `native_index._install_hook_copy` + `.digest` with Go/bash, or commit the release binary to the plugin. | `run.py` 823, `python-launcher.sh` 847, `toidx_fetch.py` 88, parts of `native_index.py` 468 | M | - | `fd_*.go`, `hook.go` | yes, but **touches `hook.go` and hooks.json**: one session only |
| **C1** | **collect** (`collect_sessions`, trends.db ingest; spool drain) | `sessions.py` 2,877 + trends parts + `transcript_backfill`, `session_store_spool` | L | compute kinds (existing) | `col_*.go` | yes |
| **C2** | **dashboard** (`generate_standalone_dashboard`: data model + 4 MB HTML render + status-bar cache) | `dashboard.py` 3,345, `savings.py` 7,151, `cache_policy.py` 6,330, `audit.py` 5,807, `trends.py` 2,258, detectors 1,730, many `_measure/*` helpers | **XL** (≈30-38k fn-lines) | C1 (reads trends.db) | `db_*.go` | split by card/section across sessions once the data contract is written down |
| **C3** | Flush worker shell: lock, throttle, checkpoint, retention cleanups (quality cache, archives, checkpoint events, trends prune, orphan data dirs) | `lifecycle.py:157-299`, `keepwarm_safety.run_flush_worker` | M | C1, C2 (or keep spawning Python for those two parts meanwhile) | `fl_*.go` | yes |
| **D1** | **Daemon server** `toidx serve` (static HTML, token/CSRF, localhost checks, regenerate job, ping magic, session-turns) | generated `dashboard-server.py` 990 | M | C1/C2 for the regen children (else keep spawning `measure.py`) | `dm_*.go` | yes |
| **D2** | Daemon install/ensure/revive on Windows (schtasks XML, daemon-token, version update, sweep, `daemon-revive`, `setup-daemon`) | `daemon.py` Windows paths ≈3-4k | M | D1 | `dm_install*.go` | after D1; coordinate with ss (`daemon_ensure`/`daemon_update` blocks) |
| **D3** | Daemon endpoints that mutate config: `v5` toggles, `api-manage` skill/MCP archive/enable | cli `v5`/`api-manage` branches + `audit`/`lifecycle` helpers | M | D1 | `dm_api*.go` | yes |
| **E1** | `expand` CLI as `toidx expand` (archive manifest, windows `--lines/--start/--match/--search/--list`); change the emitted pointer strings in Go | `cli.py:2075` branch, `archive_window.py` 274, `recovery_output.py` 172, `archive_verify.py` 165 | M | B (binary path known to the model) | `ex_*.go` | yes; re-record goldens |
| **E2** | Code map: `codemap.py refresh/outline`, index builder, structure maps for read-cache deny paths | `structure_map.py` 2,858, `structure_map_ts.py` 676, `codemap_index.py` 745, `codemap.py` 302, `codemap_reread.py` 161, `delta_serve`/`big_noncode_read` | L (Python-AST parity is the hard part) | - | `cm_*.go`, `sm_*.go` | yes |
| **F** | Desktop mod commands: `status-bar` (+ `--sync`), `mod-action`, `keepwarm-decide`, `compact-capture`; mod calls toidx | `dashboard.py` status-bar parts, `status_bar_refresh` 253, `status_bar_lock` 117, `mod_*_booking` ≈640, `keepwarm_*` | M | C2 for the savings figures | `dk_*.go` + desktop TS | yes |
| **G** | **Cut-over:** remove pins (`*NativePins`, `pinsMatch`), every `rgPython`/`spawnWaitFed` hand-off, interpreter, `TOKEN_OPTIMIZER_NATIVE_*=0` switches that mean "use Python"; freeze golden fixtures; drop `hook_equivalence*` from CI | - | S-M | all of A-F you choose to keep | many files | **no**: last, alone |
| **H** | Delete Python | see 5.1/5.2 | - | G | - | last |

**Parallel waves.** Sessions touching disjoint files.

1. A1, A2, A3, A4, B, E2 (after ss/pc/pf land)
2. C1, D1, E1
3. C2 (split), C3, D2, D3, F
4. G
5. H

**Riskiest packages.** Other components read these data formats.

- **C1/C2:**
  - `trends.db` (SQLite schema, migrations `_init_trends_db`, the `session_activity` view)
    is read by the dashboard, quality checks, `ups_quality.go` (`_init_trends_db` hand-offs
    at `ups_quality.go:232,236`), skills and the desktop mod.
  - Dashboard HTML/JSON is read by the browser page, its JS and the daemon.
  - Status-bar cache JSON is read by `statusline.js` and the desktop mod.
  - XL size, and the dashboard's number semantics (Neumaier sums, `round` half-even, local
    time) are already the hardest part of `compute.go`.
- **B:**
  - Plugin installation: hooks.json bootstrap and binary distribution. A mistake disables
    every hook. The launcher's "exit 0 on any failure" guarantee must be kept.
  - `config.json` consent writes.
- **D2/D3:**
  - Scheduled-task XML.
  - `settings.json` / MCP config rewrites (api-manage, v5).
  - `daemon-token` (CSRF secret).
- **E1:** archive manifests and the `expand` contract the model depends on; old pointers in
  existing transcripts still say `measure.py expand`. Keep a shim or accept that they break.
- **E2:** Python `ast` parity for outlines (structure-map output is model-visible and stored
  in session stores).
- **Already shared and stable** (keep byte-compatible): per-session SQLite stores
  (`session_store`), `quality-cache-<sid>.json`, checkpoints, `hook-status.json`,
  `config.json` flags.

**Features with no clean Go equivalent, which need a decision:**

- `<config>/extensions/post_flush.py` (executes user Python, `lifecycle.py:302`): drop it, or
  keep an optional Python call.
- Custom credential-redaction pattern files (Python `re` with lookarounds): `redact_custom.go`
  exists. Which patterns hand off was not verified. **[u]**
- Skills and commands built on `measure.py` (5.2): out of the chosen scope; deleting them
  is a feature cut.

---

## 7. A1 / A4 follow-up: what is native now, and every Python spawn left in Stop, SessionEnd and the quality tick

State after the A1 and A4 commits (`pt_quality_margin.go`, `st_capture.go`; quirks in `tails-spec.md`).
**[v]** = read in the source.

### 7.1 Done

| Was | Now |
|---|---|
| PostToolUse `quality_due_margin`: marker 115-120 s old (about 2.8 % of calls) handed the whole hook to Python | Decided natively at the quality handler's turn (`ptQMarginTick`), as Python's gate does. Not due (almost always): nothing written. Due: the same tick code runs. A late tick whose plan is unsure is dropped and re-planned by the next call (`tails-spec.md`). |
| Stop `capture_cold_quality_cache...` | `parseCold` in `stPlanCapture`: the cold cache is scored from the transcript (`pf_cold.go`). |
| Stop `capture_<transcript path that does not resolve>` (transcript file not there yet) | `ptQResolveMissing` (`Path.resolve()` of a missing leaf) and the placeholder checkpoint. Only Stop sets `resolveMissing`; `pc_capture.go` can switch it on for the PreCompact and StopFailure captures. |

Still handed off in `st_run.go` and judged **not worth porting now** (each needs more than a branch):

- `stop_identity` (`st_run.go:208`): a Stop payload without both `session_id` and `transcript_path`.
  Claude Code always sends both; only hand-made payloads hit it. Port: infer the transcript with
  `pfCurrentTranscript` (`pf_run.go:301`), give `compactCapture` a pre-resolved file (the inferred path is
  not confined), build the worker args as `keepwarm_safety.stop_flush_args` does. S, but near-zero traffic.
- `not_local` (cloud runs the flush inline), `claude_home`, `snap_dir`, `status_json`, `payload`,
  `measure_path`, `stdin`, `no_stdin`, `switch_off`, `pins`: infrastructure or exotic input.
  `measure_path` and `pins` disappear in cut-over package G, because the worker spawn is replaced.
- `capture_*` still handed off by the shared engine: custom redaction patterns, `TZ` set, an extraction shape
  the port does not judge, a transcript symlink. Same list for PreCompact and the tick.

### 7.2 The detached spawns that remain

**S1. `session-end-flush-worker` (every native Stop and SessionEnd).** `st_run.go:227` builds
`<pythonw> measure.py session-end-flush-worker --trigger stop|end [--quiet] --defer [--session-id S
--transcript-path T]`; `stSpawnDetached` (`st_spawn_windows.go:41`) starts it, `TOKEN_OPTIMIZER_RUNTIME=claude`.
Entry: `cli.py:384` → `keepwarm_safety.run_flush_worker` (`keepwarm_safety.py:765`; on Windows the arm record
and the terminal watcher are POSIX-only and inert) → `lifecycle._run_session_end_flush_worker`
(`lifecycle.py:157-299`). In order **[v]**:

| # | Step | Python | Reads / writes | What a Go replacement needs |
|---|---|---|---|---|
| 1 | flush singleton | `session_flush_lock.acquire` (`session_flush_lock.py:34`): file lock `snap/.session-end-flush.guard` plus directory `snap/.session-end-flush.lock` with `owner` = `"<pid> <uuid hex>"`; a stale marker is taken over when its owner pid is gone (`owner_is_gone`) or, with no owner file, when older than 120 s | the harness pre-creates the lock directory so the worker only records "skipped" | `hook_provenance._acquire` (an OS file lock) and `owner_is_gone` (`lease_candidate_cleanup.py`). `pt_lease.go` has the lease half; check it covers the guard file. S |
| 2 | status on skip | `_record_hook_status("stop_flush", ...)` (`lifecycle.py:107`): read-modify-write of `hook-status.json`, `json.dumps(indent=2)`, `os.replace` | same file `st_run.go` writes with `stWriteStatus` | reuse `stPlanStatus`/`stWriteStatus`. S |
| 3 | throttle | `_session_refresh_due` (`lifecycle.py:36`): `snap/.last-session-end-refresh` younger than 2 min means "skipped: last refresh and checkpoint were under 2 minutes ago"; otherwise touch it | marker file | trivial. The throttle runs inside the worker only because the worker is Python; a native Stop could check it **before spawning**, which would skip the spawn on every Stop inside the 2-minute window (rate not measured). See 7.3. S |
| 4 | collect | `collect_sessions(days=90, quiet=True, rebuild=False)` (`sessions.py:2223`, 481 lines): first-ever run is a deep backfill (`.initial-backfill-done`, `.initial-backfill-attempts`, `_INITIAL_BACKFILL_DAYS`, cap `_INITIAL_BACKFILL_MAX_ATTEMPTS`) | writes **trends.db** (`session_log`, `savings_events`, ...) | package C1 (L). The compute kinds (`compute.go`, `session.go`, `turns.go`, `counted.go`, `product.go`) cover the parse, not the aggregation or the writes |
| 5 | dashboard | `generate_standalone_dashboard(quiet=True)` (`dashboard.py:1294`), skipped when `_remote_lean_profile`, `_dashboard_hook_backoff_active` (`lifecycle.py:676`) or `_dashboard_selfheal_inflight` (`:733`); on `_HookTimeout` it spawns `_spawn_detached_dashboard_selfheal` (`lifecycle.py:595`, a second detached `measure.py dashboard`) | 4 MB HTML, status-bar cache | package C2 (XL). Until then the native Stop can spawn `measure.py dashboard --quiet` itself instead of the whole worker |
| 6 | checkpoint | `_flush_capture_checkpoint` (`lifecycle.py:131`): `compact_capture(trigger=<stop\|end>, backfill_tools=True, session_id, transcript_path)` and `_record_hook_status("stop_capture", ...)` | a second checkpoint with the worker's trigger | the A4 engine (`compactCapture`) already does it. For SessionEnd it is the only checkpoint. S, but `st_capture.go` would need `trigger: "end"` and the `stop_capture` status line |
| 7 | retention | `_cleanup_quality_cache` (`continuity.py:4484`: delete `quality-cache-*.json`, `once-*.json`, `resumable-*.json` older than `_QUALITY_CACHE_RETENTION_DAYS`); `archive_result.cleanup_old_archives` (`archive_result.py:401`); `plugin_env.reclaim_orphaned_plugin_data_dirs` (`plugin_env.py:317`); `_rotate_checkpoint_events` (`continuity.py:4514`: keep the last `_CHECKPOINT_EVENT_MAX` lines, rewrite with `\n`); `_prune_trends_db` (`continuity.py:4539`: four `DELETE`s, `PRAGMA journal_mode=WAL`) | files and trends.db | each S. `pt_quality_ckretention.go` already ports the checkpoint-directory retention; the others are new. They can run in the Stop hook itself (they are cheap) |
| 8 | post-flush extension | `_run_post_flush_extensions` (`lifecycle.py:302`): execs `<config>/extensions/post_flush.py` if present (owner/permission checks on POSIX, 1 MB cap, `run(context)`; stderr lines for every refusal) | user Python | cannot be ported: it **executes user Python**. Decision for the user: drop it, or keep one optional `python post_flush.py`-style call. Only runs when the file exists |
| 9 | status | `_record_hook_status("stop_flush", "ran" or "timed out: ..." or "error: ...")` | `hook-status.json` | see 2 |

`_install_hook_budget(budget_seconds)` bounds the worker; for the detached worker it is the deadline of the
`session-end-flush-worker` dispatch (not logged).

**S2. `daemon-revive` (quality tick).** `pt_quality_daemon_windows.go:250-261` starts
`<pythonw> measure.py daemon-revive` when the daemon's port 24842 does not answer `/__to_ping` and the
scheduled task `TokenOptimizerDashboard` is not running; one probe per 60 s, one revive per 300 s.
Python: `cli.py:1210` → `daemon._ensure_dashboard_daemon(force=True)` (`daemon.py:5871-6027`), then writes
`snap/daemon-revive-last.json` (`{"ts": int, "status": str}`). The function: sandbox/lean/`daemon_disabled`
gates, the install-failed marker, `_daemon_service_installed` (`schtasks /Query`), `_verify_daemon_port`,
`_scheduler_install_refused`, and then **restart** (installed but dead: `_restart_dashboard_daemon`) or
**install** (`_ensure_dashboard_file` regenerates `dashboard-server.py` from the 1,029-line template,
`_get_or_create_daemon_token`, `_install_task_scheduler_daemon` builds the task XML). Same function as the
SessionStart `daemon_ensure` block (`ss_eh_daemon_windows.go:40`), which the `ss` session spawns as well.
Go replacement = package D2 (restart: `schtasks /Run` or `/End`+`/Run` plus the landing check; install: the XML
and the server script, which D1 turns into `toidx serve`). Until D1, both stay spawns. The revive is rare
(daemon dead), so its cost is not a hot path.

**S3. Spawns other sessions own** (listed for completeness, not touched): SessionStart
`subagent-cache scan` and `recommendations refresh` (`ss_eh_misc_subagent_windows.go:353,395`),
`daemon-revive` (`ss_eh_daemon_windows.go:49`), codemap refresh (`ss_codemap.go:39`, `ch_hint.go`).

### 7.3 Suggested order for the Stop side

1. **Throttle before the spawn** (S, no Python read needed): the worker's step 3 only touches a marker.
   A native Stop that checks `.last-session-end-refresh` first and skips the spawn when it is under 2 min old
   removes most Python starts from the Stop hook with no change to what the worker does when it does run.
   The marker must then be touched by the hook, not the worker, in the same cases. Not done here because it
   changes the order of the marker write relative to the lock (step 1 comes first in Python); it needs a
   scenario in the equivalence harness for "lock held and marker young". Left for C3.
2. **C3** (flush shell: steps 1, 2, 3, 6, 7, 9 in Go) with steps 4 and 5 still spawned as
   `measure.py collect` / `measure.py dashboard` until C1/C2 land. This already removes Python from every
   Stop that is throttled or has nothing to collect.
3. **C1, C2** as in section 6.
4. Decide step 8 (`post_flush.py`).
