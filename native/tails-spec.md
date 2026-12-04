# Tails of PostToolUse and Stop/SessionEnd (pt_quality_margin.go, st_capture*.go)

Work packages A1 and A4 of `PYTHON-REMOVAL-INVENTORY.md` section 6. Everything else about these two hooks
is in the code comments of `pt_*.go` and `st_run.go`.

## A1: the margin band of the quality tick (`pt_quality_margin.go`)

Hook: PostToolUse. `posttooluse_runner` hands its `quality-cache --throttle-only` entry to
`quality_cache_gate.main`, whose `_tick_due` stats the per-session throttle marker
(`<claude home>/token-optimizer/.quality-cache-throttle-<stem>`) and returns 0 unless the marker is at least
120 s old, measured at the moment of that stat: after Bash compression, archive, context_intel and the
read-cache invalidation, a few hundred milliseconds into a Python process.

Go used to answer "idle" below 115 s, plan the tick from 120 s, and hand the 115-120 s band to Python
(`quality_due_margin`, about 2.8 % of PostToolUse calls). Now:

1. Marker younger than 115 s (`ptQualityIdle`): idle, as before.
2. Marker 120 s or older at the start: due, planned up front (`ptPlanDueTick`), hand-off allowed, as before.
3. Marker in between (`ptQMarkerMargin`): the quality handler, which is the last handler in both
   implementations, stats the marker again at its own turn and decides with the clock of that instant.
   Not due (nearly always): `return 0`, nothing written. Due: the tick is planned and run right there.

Contracts kept: stdout/systemMessage of the tick, the quality cache and marker writes, checkpoints, the
tripwire sidecar: identical code to a tick that was due at the start.

## Ported Python quirks

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| The throttle decision is taken at the *end* of the runner, not at its start, so the same marker age can be idle in one run and due in the next depending on how long the earlier handlers took | `quality_cache_gate._tick_due` called from `posttooluse_runner._delegate_to_quality_cache_gate` after the other handlers | `ptQMarginTick` re-stats the marker at the handler's turn (`ptQLateNow`) | It is the observable behaviour; the band only ever shifts a tick by one tool call. |
| Any `OSError` while stating the marker (missing, denied, vanished) means "not due" | `_tick_due` `except (OSError, TypeError, ValueError)` | late check: a stat error returns no tick; the up-front classification hands an error other than "missing" off (`quality_due_marker_stat`) | A path this port cannot judge stays with Python. |
| A margin tick that turns due late, but whose plan is unsure (no `transcript_path`, custom redaction, an unreadable transcript shape, ...), cannot hand off because earlier handlers have written. The tick is **dropped**: marker untouched, so the next call finds it 120 s+ old, plans it up front and hands it off | Python would run `quality_cache` in this call | `ptQMarginTick.late` returns nil on any panic | Deviation, bounded: the quality refresh is delayed by one tool call; the next call takes the normal due path. About 2 % of the 2.8 % margin calls, and only when the plan is unsure. |
| `quality_due_marker_stat`, `quality_due_host`, `quality_due_marker_name` replace the old catch-all `quality_due_margin` in the hand-off log | - | `ptQualityMarkerState` | Logging only. |

## A4: the Stop checkpoint with a cold quality cache (`st_capture.go`)

Hook: Stop (not SessionEnd, which only marks the session ended). `stop_runner._sub_compact_capture_stop`
calls `continuity.compact_capture(trigger="stop")`. `quality-cache-<stem>.json` missing, unreadable or
without a `score` is a cold cache: Python re-parses the whole transcript
(`_parse_jsonl_for_quality` + `compute_quality_score`) to fill the checkpoint's quality block. That used to be
the `capture_cold_quality_cache...` hand-off. Now `stPlanCapture` sets `parseCold`, the engine switch the
PreCompact and pre-fanout ports already use (`pf_cold.go`).

Contracts kept: checkpoint `.md` and `.json` sidecar, the `Quality:`/`Fill:` header, the checkpoint event,
retention cleanups, the redaction status file; no stdout, exit 0.

### Ported Python quirks (A4)

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| A cache file that is valid JSON but has no `score` (or `score: null`) is cold; the cold summary replaces the cache blob only inside the checkpoint, the cache file is not written | `compact_capture`: `cached.get("score") is not None` | `compactCapture` (`pt_quality_capture.go`) | Same rule as PreCompact. |
| The cold summary has `topic` = `None` (the parsed quality data has no `topic` key) and `total_messages`, `decisions_found`, `model`, `compactions` added | `compact_capture` | `coldQualitySummary` (`pf_cold.go`) | The checkpoint prints no topic line for a cold session. |
| A `ParseFailure` (empty, unreadable or too large file) is falsy: no quality block, no `Quality:` in the header, fill from nothing | `if quality_data:` | `coldQualitySummary` returns nil | Rendering. |
| A transcript path that does not exist is not rejected: `Path.resolve()` (non-strict) returns the existing ancestor, resolved, plus the missing tail, so the confinement check still applies and the checkpoint is the placeholder (`Note: No transcript data available`, `placeholder=True` event). A missing component that is a dangling symlink resolves differently in Python and is handed off | `_confine_transcript_path` -> `compact_capture` | `ptQResolveMissing`, `confineTranscriptPathOpt(missingOK)`; Stop only (`resolveMissing`). The PreCompact/StopFailure capture (`pc_capture.go`) still hands this off | Same on the supported OS. `pc_capture` can switch the flag on. |
| The capture runs inside the runner's shared 13 s deadline, not its own 8 s: only the process exit at 13 s stops it, and then the flush worker is never started | `_runner_budget(8)` only gates *starting* the capture (`budget < 0.1`) | `startPtDeadline(stStopBudget)` | A long cold parse can cost the flush worker of that Stop; the next Stop or SessionEnd starts it. |
