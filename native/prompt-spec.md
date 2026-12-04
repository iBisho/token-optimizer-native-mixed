# UserPromptSubmit native port (ups_*.go)

`toidx hook run.py hooks/userpromptsubmit_runner.py` answers a UserPromptSubmit payload in Go. The
Python is the reference (`hooks/userpromptsubmit_runner.py` and everything it calls). The
equivalence harness is `native/tests/hook_equivalence_prompt.py` (CI runs it and records the
`prompt-fixtures` artifact that `TestPromptGolden` replays).

## Runner order (ups_run.go)

1. Read the payload once (cap 1,000,000 bytes). Not an object: hand off.
2. Consent gate (`checkConsent`); a non-local host (Cowork, cloud) hands off (`not_local`).
3. Plan (read-only, `ptQFail` = hand off), then run (writes and prints), one shared 18 s deadline:
   1. cold-session guard (`ups_cold.go`, `ups_cold_warn.go`): pass or warn
   2. prompt continuity (`ups_continuity.go`): the lightweight hint, or the lean resume
      (`ups_resume.go`, `ups_resume_credit.go`, `ups_resume_book.go`)
   3. verbosity steer (`TOKEN_OPTIMIZER_VERBOSITY_STEER=1`: hands off)
   4. quality tick (`ups_quality.go`): throttle, `--warn`, and the missing-cache bootstrap
      (`ups_boot.go`)
4. Every subcommand's stdout joins one JSON envelope (`ups_envelope.go`); a subcommand's stderr goes
   to `userpromptsubmit_diagnostics.log`.

Hand-offs are logged in `~/.cache/token-optimizer/native-hook/prompt-handoffs-<day>.log`.

## Hand-offs that remain (temporary fallbacks)

Goal: zero Python. Every row is a fallback a later slice should port.

| Where | Reason code | Python function it falls into | Triggers when |
|---|---|---|---|
| `ups_run.go:216` | `verbosity_steer` | `quality_archive.run_verbosity_steer` (+ `is_concise_output_style_active`, `_find_current_session_jsonl`, `_calibrate_prior_verbosity_nudges`, `_verbosity_measured_savings`, `_transcript_request_outputs`, `_log_savings_event("verbosity_steer")`, the cooldown write into the quality cache) | `TOKEN_OPTIMIZER_VERBOSITY_STEER=1` (opt-in, never set by default) |
| `ups_cold.go:236` | `cold_guard_ask_mode...` | `cold_guard.evaluate` ask branch (`_checkpoint_in_worker`, `_prompt_fingerprint`, a held prompt, `keepwarm_safety.session_owner`) | `TOKEN_OPTIMIZER_COLD_GUARD=ask` or `cold_guard_mode: ask` on a cold session |
| `ups_cold.go:230` | `cold_guard_marker_with_ask_mode_history` | `cold_guard._publish` (history merge), `_blocks` | the session's marker holds a held prompt |
| `ups_cold.go:65` | `cold_guard_marker_older...` | `cold_guard._prune` | a marker is older than 14 days (removed under a lease) |
| `ups_resume_credit.go:209` | `resume_credit_from_the_checkpoint_working_set` | `continuity._checkpoint_restore_recovery_tokens` (`SessionStore.get_active_read_tokens`) | the resumed session has no transcript left |
| `ups_resume_book.go:31-61`, `ups_cold_warn.go` | `pricing_*`, `prices_json_*` | the built-in rate literals of `measure.py` | pinned pricing date, bundled prices off, a prices file override, an unreadable or odd `prices.json` |
| `ups_resume.go:81` | `resume_threshold_override` | `_float_env` / `_int_env` | `TOKEN_OPTIMIZER_RESUME_TOPIC_BAR` or `..._RECENCY_MIN` is set |
| `ups_quality.go:247,251` | `record_emitted_would_run_init_trends_db...` | `_init_trends_db` | an unmigrated or missing `trends.db` when a nudge row must be written |
| `ups_run.go:196` | `not_local` | harness-only `ensure-health`, `quality-cache --force`, `compact-restore` | Cowork or cloud hosts |
| `ups_quality.go:61` | `no_transcript_path...` | `quality_cache` (`_find_current_session_jsonl`) | the payload has no `transcript_path` |
| everywhere | `*_unicode`, `str_lower_*`, `int_*` | the Python string/int semantics the port cannot reproduce exactly | exotic non-ASCII, invalid UTF-8, oversized numbers |

## Ported Python quirks

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| `str.casefold()` of a project path is only ever compared, so simple case folding (the orbit minimum of `unicode.SimpleFold`) gives the same equivalence classes; the characters with a *full* folding (ß, ligatures, Greek with ypogegrammeni, ...) change the length and hand off | `_norm` in `_checkpoint_in_project`, `_cwd_roots` | `upsCasefoldNonASCII` | Same decisions as Python; nothing is printed from the folded text. |
| A transcript that is missing (or not written yet) makes `quality_cache` return `None` without any output; the throttle pulse still runs | `quality_cache` | `upsPlanTick` (`plan == nil`) | Same silence as Python. |
| `Path.resolve()` is non-strict: a path whose tail does not exist yet resolves its longest existing prefix | `_confine_transcript_path` | `upsResolveNonStrict` | A brand-new session's transcript path is confined, not rejected. |
| The recovery run of the missing-cache bootstrap reuses the first attempt's plan; its marker `once-quality-cache-force-<sid>.json` is written only when a score came out and the cache's `timestamp` equals the plan's | `_sub_quality_cache_force` | `upsTick.runBootRetry` | Same marker semantics. |
| The bootstrap holds a 2 s lease (`TOKEN_OPTIMIZER_QUALITY_BOOTSTRAP_LOCK_TIMEOUT`) and re-reads the cache once it has it (double-checked) | `quality_cache` | `upsTick.lockLease`, `cacheWrittenByOther` | A racing prompt does not recompute. |
| A named session id wins and is scoped to this project; a *keyworded* id ("session <id>") gets the confident footer, a bare UUID the conditional one; an id that matches nothing returns `""` unless the prompt also asks to resume | `_continuity_resume_block` | `upsResumeBlockOf` | Never silently substitutes another session. |
| Topic winner: stable sort by (score, created) descending; with no topic the freshest same-project checkpoint, rejected when older than 480 min (by the checkpoint's `created`) | `_continuity_resume_block` | `upsResumeBlockOf` | Same pick. |
| `build_lean_resume_context` bounds: `max_chars=3500` counted in code points, header and footer reserved, overflow prints `- [... lean-truncated]`; thin tier when no sidecar survives | `build_lean_resume_context` | `upsBuildLean` | Same text. |
| The `resume_lean` credit is booked while the block is built, **before** the dedup check, on every build; one credit per target session ever (`session_id OR session_uuid`), enforced again by the INSERT's `WHERE NOT EXISTS` | `_log_resume_lean_savings` | `upsCheckResumeCredit`, `upsContJob.run` | A deduped block still books a credit that failed earlier. |
| The avoided tokens are `last-turn context - 30000 - estimate(block)`; the transcript tail is the last 4 MB (partial first line dropped), `bytes.splitlines()` | `_transcript_last_turn` | `upsLastTurnOf` | Same number. |
| Rate: `rates.get(rate_key) or rates.get("input", 3.0)` (a zero cache rate falls back to input); the exact card's rate is used `or` the family rate (a 0.0 exact rate falls back too) | `_log_resume_lean_savings` | `upsPlanResumeBook` | Same price. |
| `_counted_exact_card` without a prompt length returns `None` for a card that also has a long-context table (`haiku_5_5`) | `savings._counted_exact_card` | `upsExactCard` | The family card stays. |
| Cold-guard warn: Windows reads the last 1 MiB (`_bounded_last_usage`); an unknown TTL kind prices the re-read at the 5m write rate; `idle >= 3600` always (`max(3600, lifetime)`) | `cold_guard.evaluate` | `upsColdLastUsage`, `upsKeepwarmTTL` | Same decision. |
| `f"{x:,.0f}K"` and `f"${x:,.2f}"` round half to even on the exact binary value | `cold_guard.texts` | `upsCommas` over `strconv.FormatFloat` | Same digits. |
| The marker is published under `.markers.lease` (25 ms, `reclaim_released=True`) after rechecking `gap_key` and `told_at`; a lost race prints nothing | `cold_guard._publish` | `upsColdWarn.publish` | A racing hook tells once. |
| The compression event's first redaction of the process writes `redact-patterns-status.json` (custom patterns or an unwritable status hand off at plan time) | `credential_patterns._custom_state` via `_log_compression_event` | `upsColdWarn.run` (`ptRun.redactStatus`, shared with the tick) | The file exists after a cold warn exactly as after Python's. |
| The cold-guard warning leads the envelope (it is captured before the other subcommands); a held prompt would have its own envelope (ask mode, Python's) | `_sub_cold_guard` | `upsPlanned.execute` | Same order. |
