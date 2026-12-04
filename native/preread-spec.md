# PreToolUse:Read tails (prr_hint.go, prr_compact.go, ...)

Work package A2 of `PYTHON-REMOVAL-INVENTORY.md` section 6. The rest of the hook is described in the code
comments of `prr_plan.go` / `prr_run.go`.

## A2a: hint credit (`prr_hint.go`)

`read_cache.handle_read` calls `SessionStore.claim_hint_follow(file_path)` before anything else touches the
ledger. A proactive hint (a RECOVERED block, `ups_hint.go`) queued one `hint_serves` row per file it named;
the first Read of that file within 4 hours marks the row credited and logs one `hint_followed` savings row of
5000 estimated tokens (`hint->read: <basename>`).

The old port handed the call to Python (`hint_pending`) whenever ANY uncredited row younger than 4 h existed,
which made 44 % of the Reads of a session Python's. Python only looks at rows of the file being read, so the
plan now does too: a cheap "any fresh uncredited row" probe, then, only when it hits, the match on the
normalized path and the raw path. A hit plans the savings row (model and price as for the other savings rows,
`prr_savings.go`); the run executes `claim_hint_follow` and writes the row when the UPDATE changed one.

### Ported Python quirks

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| Both `normalize_hint_path(file_path)` and the raw `str(file_path)` are tried, because rows queued before the normalization existed hold raw paths | `claim_hint_follow` `keys = (...)` | `prrHintMatch` (`upsNormalizeHintPath` + raw) | Same SELECT/UPDATE with `file_path IN (?, ?)`. A path whose realpath this port cannot spell (non-ASCII, `~`, UNC) hands off as `hint_path`, but only while a fresh uncredited row exists. |
| The window is `served_at >= now - 4 h`; a row older than that is never credited, not even later | `HINT_FOLLOW_MAX_AGE_SECONDS` | `prrHintFollowMaxAge` | Conservative credit. |
| The savings row is written only when the UPDATE changed a row, and a failure of the UPDATE, the commit or the savings write is swallowed: the hint can stay credited without a savings row | `try: ... except Exception: pass` | `prrHintClaim.run` | Observable DB state. |
| The credit is committed before the compaction scan, so a boundary found in the same call deletes the (now credited) rows with the rest of `hint_serves` | `handle_read` order | `runStore` runs the claim first | The savings row stays. |

## A2b: compaction reset (`prr_compact.go`)

`handle_read` calls `_scan_for_compaction(store, transcript_path)`; a boundary not acted on before resets the
read ledger (`reset_context_state`, or `clear_file_entries` for a subagent) and the read is judged against the
empty ledger. The old port stopped at "a boundary exists" (`compaction`, 47 of 228 hand-offs) because the
`seen` / watermark bookkeeping and the reset were not ported. Now `prrScanCompaction` is the whole scan and
`prrPlanReset` / `prrResetPlan.run` the reset; the plan continues as a first read (view without ledger row,
epoch + 1).

Main session (`agent_id` empty): one transaction deletes `file_reads`, `cached_content`, `command_outputs`,
`command_run_streaks`, `hint_serves`, the `shadow_fr:*` / `active_fr:*` keys of `session_meta` and bumps
`reset_epoch`; then `mark_context_reset` stamps `<snap>/tool-archive/<sid>/context_reset_at`. Subagent: only
`file_reads` and the epoch (no marker; the MCP re-fetch guard is the marker's reader).

### Ported Python quirks

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| The cursor is a per-transcript offset map (`paths`, newest last, 32 kept, oldest evicted first with its watermark), the acted-on boundary ids (`seen`, last 256) and the tool-eviction watermarks (`cm`); JSON written with `json.dumps` defaults | `_scan_for_compaction`, `_load_compact_cursor` | `prrScanCompaction`, `prrLoadCompactCursor` | Other readers (PostToolUse `cat` plan, Python) read the same `compact_scan_cursor` row. |
| Boundary id: `u:<uuid[:80]>` when the row has a non-empty string uuid, else `h:` + first 20 hex of `sha1(<transcript path>@<line offset> NUL line.strip())`; `strip()` is the ASCII-whitespace `bytes.strip` | `compact_markers.compact_boundary_id` | `prrCompactBoundaryID` | The hash depends on the path as the hook received it and on the byte offset of the line. |
| A tool eviction (`client_cut_tool_uses`, `clear_tool_uses*` edits) counts only when a cumulative total rises above the per-transcript watermark; a real boundary resets the watermark to 0 | `should_invalidate_for_id` | `prrShouldInvalidate` | The API repeats `applied_edits` on later responses. |
| A transcript that is missing, not a regular file or unreadable is "no compaction" and leaves the cursor alone; one that shrank is rescanned from 0 | `_scan_for_compaction` | same | - |
| The scan stops after 0.25 s and resumes next time | `_COMPACT_SCAN_MAX_SECONDS` | not reproduced: a delta over 64 MiB hands off (`compact_scan`); a smaller one is read whole | A 1 MiB chunk never outruns the budget except on a very slow disk. |
| Cursor shapes whose `int()` is not followed (floats, strings, bools, the pre-map `{"path": ..}` shape, repeated keys) hand off | `_load_compact_cursor` try/except | `prrCursorInt` | Rare, Python decides. |
| The reset runs in one `with conn:` transaction; the cursor is written BEFORE it | `handle_read` | Same order (the rowid order of `session_meta` is observable and the equivalence dump compares it). A reset the store refuses puts the previous cursor back (or deletes the row) and hands the whole call to Python (`reset_failed`), so Python finds the boundary again | Python in that case lost the boundary (cursor advanced, ledger kept); the Go hand-back cannot. A busy store only. |
| `context_reset_at` holds `repr(max(now, previous))`, published with an exclusive create of `.context-reset-<pid>-<uuid>.tmp`, fsync, `os.replace`, under an OS byte-lock on `session-store/.context-reset-guard-<n>` (n = `sha256(marker path)[0] & 15`, waits up to 2 s); stale temporaries of dead writers older than a day are swept first | `context_reset_marker.publish` | `prrMarkContextReset`, `prrExclusive` (`prr_compact_windows.go`) | The same lock files are taken by the Python writers. A busy lock or an OSError prints `[Session Store] Context reset marker not updated: ...` to stderr and the read goes on. |
| `mark_context_reset` runs only for the main session; `snapshot_reset_epoch` is read after the reset | `handle_read` | `prrPlanReset` bumps the planned epoch | - |

## A2d: a file that is not there (`prr_gone.go`)

`Path(raw).resolve()` is non-strict, so a missing file still has a path; the two `os.stat` failures in `_handle_read_impl` are then answered natively: no ledger entry = exit `first_read`, nothing written, no decision line; a ledger entry = the repeated-tool-use check first, then `delete_file_entry`, exit `file_unavailable` and an allow decision `file_deleted` (`file_tokens_est` = the entry's `tokens_est`).

### Ported Python quirks

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| The longest existing prefix is resolved (symlinks, drive-letter case), the missing rest is appended exactly as typed | `Path.resolve()` non-strict | `prrResolveMissing` | Only plain ASCII tails (`[A-Za-z0-9_.-]`, no trailing dot, no device names such as `NUL`/`COM1`) and clean absolute paths are followed; everything else hands off as `path`. |
| A missing file with no entry sets exit_reason `first_read` BEFORE the stat, so the funnel row says `first_read` although nothing was read; the funnel state is `false` | `funnel.row["exit_reason"] = "first_read"` | `prrOpMissing` | Observable in `structure_funnel.jsonl`. |
| The entry is deleted before the decision line; a failed DELETE ends the call without it | no try/except around `store.delete_file_entry` | `prrDeleteEntry`; on failure `decName` is cleared | - |
| `file_deleted` is logged with the stored `tokens_est` untouched (not recomputed) and no savings row; `last_tool_use_id` is set on the dict only, never saved (the row is gone) | `entry["last_tool_use_id"] = ...` | not reproduced (not observable) | - |
| Only "does not exist" is followed; a permission or other stat error hands off as `stat` | `except OSError` | `errors.Is(err, fs.ErrNotExist)` | Windows reports these differently from Go. |

## A2c: code-map follow-up note (`prr_codemap.go`)

`_codemap("note_read", file_path)` runs at the top of the store branch, before the store is opened (`codemap_reread.note_read` -> `codemap_ledger.note_read`). A lookup that answered a question leaves `<snap>/codemap/pending.json` (`paths`: file -> lookup ids, `until`: end of the follow-up window). A Read of a covered file inside the window inserts one `codemap_reads` row per lookup id and bumps `codemap_events.reads_after`; a Read of anything after the window closed deletes the file.

### Ported Python quirks

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| A missing, unreadable, non-UTF-8 or directory pending file, invalid JSON, or a non-object are all `{}`: nothing happens and the file stays | `_read_pending` try/except | `prrPlanCodemap` | Observable (file kept). |
| A missing, zero, empty or non-numeric-falsy `until` counts as 0, so the window is closed and the Read deletes the file even when `paths` is present | `float(data.get("until") or 0) < time.time()` | `prrPlanCodemap` (`expired`) | The deletion is observable. |
| `paths` that is not an object (list, number) makes `.get` raise: swallowed, file stays; a falsy `paths` is `{}` | `paths = data.get("paths") or {}` | same | - |
| `until: true` is 1.0 (a bool is an int), so the window is closed; a huge integer `until` overflows `float()` and is swallowed (nothing, file stays); a huge float literal is infinite (never expires) | `float(...)` | `json.Number` + `ParseFloat` | Python semantics. |
| The path is matched verbatim against the `paths` keys (the path as the hook received it, not resolved); on duplicate keys the last one wins | `paths.get(file_path)` | loop over the ordered object | - |
| trends.db is opened with timeout 3 s, `PRAGMA busy_timeout=3000`, the full `codemap_ledger._SCHEMA` script and the `codemap_failures` `stage`/`code` column checks run on every covered Read, even when only the table already exists | `_connect` | `prrCodemapSchema`, `run` | Schema text is observable in `sqlite_master`; copied byte for byte. |
| Every error (locked db, bad rows) is swallowed; the insert and the update share one commit, so a failed update leaves no `codemap_reads` row | `try/except Exception: pass` | `run` | - |
| `codemap_reads.ts_epoch` is the wall clock at the Read (masked in the equivalence dump) | `time.time()` | `ptNow()` | - |
| Not followed (hand off as `codemap_pending`): a UTF-8 BOM, a string `until`, ids that are not a list of ints (a string or dict would be iterated, a float or string raises mid-way after earlier ids were written), a pending file over 16 MiB, unsure JSON numbers | various | `prrPlanCodemap` returns `ok=false` | Rare; Python decides. |
