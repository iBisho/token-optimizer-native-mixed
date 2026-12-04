# Pre-fanout checkpoint: native port (pf_*.go)

Hook: `hooks.json` PreToolUse, matcher `Agent|Task`, async:
`run.py skills/token-optimizer/scripts/measure.py checkpoint-trigger --milestone pre-fanout --quiet`.
Python: `continuity.checkpoint_trigger` (`_measure/continuity.py`), reached through `_measure/cli.py`
(`checkpoint-trigger`), entry budget 2 s (`hook_runtime.BUDGET_PRETOOL_MEASURE`, silent).

Native: `native/toidx/pf_run.go` (dispatch in `rg_handoff.go: nativeHookFor`), `pf_cold.go` (cold cache),
the capture engine is the quality tick's `compactCapture` (`pt_quality_capture.go`).
Checks: `native/tests/hook_equivalence_fanout.py` (compare / `--record` / `--check`),
`pf_golden_test.go` replaying `native/toidx/testdata/fanout/`, `pf_run_test.go`.

## What the hook does

1. Reads the payload (64 KiB cap, `{}` when empty or not an object).
2. Finds the transcript: `session_id` -> `<claude home>/projects/*/<id>.jsonl`, else the newest `*.jsonl` of
   all project directories. No transcript: nothing happens (exit 0, no output).
3. Reads `quality-cache-<stem>.json`. In its cooldown (`last_checkpoint_epoch` + 90 s, env
   `TOKEN_OPTIMIZER_CHECKPOINT_COOLDOWN_SECONDS`) or with `pre-fanout` in `milestones_captured`: nothing happens.
4. `compact_capture(trigger="milestone-pre-fanout", fill_pct=<model-window fill>, quality_score=cache score)`
   writes `checkpoints/<sid>-<ts>-u<id>-milestone-pre-fanout.md` + `.json`, the retention cleanups and the
   checkpoint event. A cold cache (no file, or no `score`) scores the transcript first (`pf_cold.go`).
5. Only if a checkpoint was written: `milestones_captured` (sorted set), `milestone_history` (last 10),
   `last_checkpoint_epoch/trigger/path/fill_pct/quality_score` go back into the cache file.

Contracts kept: the checkpoint files, the cache's keys and their order, the savings/event rows
`compactCapture` writes. Not kept: stderr (the host ignores it), the order of the checkpoint cleanups.

## Ported Python quirks

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| A `session_id` that no transcript carries falls back to the newest transcript of *any* project, but the checkpoint is still named after the payload's id (`sanitize_session_id(session_id or stem)`); the cache that is read and written is the other transcript's | `checkpoint_trigger`, `_current_jsonl_for_hook` | `pfCurrentTranscript`, `pfPlan` | Checkpoint names are read by the restore ranking. Fix: take the id from the transcript's stem when the id found nothing. |
| `result = {"score": None, "fill_pct": None}` when the cache is missing or empty; the written cache then starts with those two keys | `checkpoint_trigger` | `pfPlan` (`onDisk` vs `result`) | Key order is visible to dashboards that diff caches. Harmless. |
| `fill_pct` passed to the capture is the model-window fill (`model_fill_pct` when `compact_window_reduced`), but `last_checkpoint_fill_pct` records the plain `fill_pct` | `_model_window_fill` vs `_record_checkpoint_metadata(fill_pct=result.get("fill_pct"))` | `pfModelFill`, `pfJob.run` | The two numbers can differ in one checkpoint. Fix: record what was captured. |
| `bool` counts as a number for `isinstance(x, (int, float))` (`model_fill_pct: true` is 1) | `_model_window_fill` | `ptQNumOf` | Python semantics of the cache's JSON. |
| `sorted(set(captured))`: the list is deduplicated and sorted by code point, not kept in capture order | `checkpoint_trigger` | `pfJob.run` (`slices.Sort`, `Compact`) | Cache format. |
| The checkpoint is written before the cache update; a non-list `milestone_history`, a non-text `milestones_captured` entry or a non-number `fill_pct` raises *after* the capture, leaving a checkpoint and a cache without the milestone (the next Agent call captures again) | `checkpoint_trigger` | planned in a dry run, handed off | Not ported as a crash: the plan hands the call to Python before anything is written. |
| `time.time()` is read for the cooldown, the milestone timestamp and the epoch separately | `_checkpoint_cooldown_remaining`, `datetime.now`, `_record_checkpoint_metadata` | `cooldownRemaining(now)`, `time.Now()` | Incidental. |
| `Path.glob("*.jsonl")` is case-insensitive on Windows, and also lists directories named `x.jsonl` | `_find_current_session_jsonl` | `pfCurrentTranscript` | Same on the supported OS. |
| An unreadable cache JSON counts as an empty cache (and is overwritten on the capture); a cache that is valid JSON but not an object crashes | `_read_quality_cache` | `ptQReadQualityCache` | The crash case is a hand-off. |

## Remaining hand-offs (Python function they fall into)

Reason codes land in `~/.cache/token-optimizer/native-hook/fanout-handoffs-<day>.log`.
Switch everything back with `TOKEN_OPTIMIZER_NATIVE_FANOUT=0`.

| Reason | Input | Python |
|---|---|---|
| `stdin`, `stdin_big`, `payload` | no EOF in time, payload over 64 KiB, JSON the port cannot read exactly, payload that is a list/number (Python prints a stderr line) | `hook_io.read_stdin_hook_input` |
| `pins` | any pinned Python module changed (`TestPfPins`) | the whole hook |
| `capture_env` | not a local Claude host (Cowork) | `runtime_env`, `_measure/runtime` |
| `capture_*` (plan) | `session_id` that is not text; the same session id in several project directories; two newest transcripts with one mtime (`max()` keeps the first of an `iterdir` order the port cannot see); a cache that is not an object or holds `milestones_captured`/`milestone_history` of another type; `fill_pct`/`score` that is not a number; a transcript path `pathlib` would resolve differently | `_current_jsonl_for_hook`, `_read_quality_cache`, `checkpoint_trigger`, `_record_checkpoint_metadata` |
| `capture_*` (engine) | everything `compactCapture` hands off for the quality tick: custom redaction patterns, `TZ` set, an extraction shape the port does not judge | `continuity.compact_capture` and the modules it calls |

Open: no Python is needed on the common path (no transcript, cooldown, milestone taken, capture with or
without a cache). The exotic rows above are the only Python left for this hook.
