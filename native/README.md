# Native fast paths

This edition keeps the original's Python code (alexgreensh/token-optimizer,
"upstream" below) and adds one Go binary, `toidx`
(dependencies: `github.com/valyala/fastjson`; for the PostToolUse runner
`github.com/ncruces/go-sqlite3`, `github.com/dlclark/regexp2` and
`golang.org/x/sys`), for the three things that made
`measure.py dashboard --user` take 5+ minutes on Windows:

1. **Re-reading gigabytes of transcripts on every regen.** Several readers
   open every raw `.jsonl` in the window, often more than once per regen,
   although each looks at a handful of fields of a few record kinds.
2. **Re-parsing every session in Python on every regen**:
   `_parse_session_jsonl` (collector, trends, savings, the weekly runway
   window over all transcripts) and `parse_session_turns` (per-turn cost).
3. **Starting PowerShell three times** for the process table, which costs
   1-20 s per start on some machines.

## How it works

### 1. Transcript projections (`toidx -cache DIR`)

For each reader there is a *profile*. `toidx` reads a transcript once and
writes a projected copy that keeps exactly the lines and fields that reader
acts on. 3 GB of transcripts become about 100 MB per profile.

Projections live in `<plugin data>/toidx/<profile>/v2/` and are named
`<sha1(profile, path)>.<size>.<mtime_ns>.jsonl`, so a projection is valid
exactly while the source file is unchanged; only changed transcripts are
re-projected, in one parallel native call.

The Python readers run unchanged over the projection, through the same line
reader. Output is identical by construction:

- A line is dropped only when the Python reader would certainly skip it.
- A line is reduced only to fields the reader reads. Values are copied as
  raw JSON bytes, never re-escaped, so a projected line is never longer than
  its source (the readers have per-line length caps).
- Anything Go is not sure about (invalid UTF-8, a stray `\r` that text mode
  would split on, JSON Go rejects but Python accepts such as `NaN`) is copied
  verbatim, so Python decides.
- `turns` and `session` skip files over 96 MB: upstream reads those through
  its own incremental SQLite index (`transcript_stream.records`).

| Profile   | Python reader                    | Reader semantics mirrored |
|-----------|----------------------------------|---------------------------|
| `turns`   | `sessions.parse_session_turns`   | binary `_raw_lines` (16 MB line cap, 8M char cap) |
| `session` | `sessions._parse_session_jsonl`  | binary `_raw_lines`, every dict record kept |
| `product` | `transcript_product.scan`        | text mode, tag pre-filter |
| `nudge`   | `nudge_followthrough._rows`      | text mode, every dict row kept (order matters) |
| `detect`  | `detectors._read_records` (five transcript detectors) | text mode, non-dict JSON lines kept (the detectors raise on them) |

### 2. Native parsers (`toidx compute`)

`native/toidx/turns.go` and `session.go` are line-for-line ports of
`parse_session_turns` and `_parse_session_jsonl` (with
`_aggregate_request_usage`, `_daily_usage_from_merged`,
`_compute_call_gap_stats`, `_billed_usage_parts`, `_price_usage_parts`,
`_get_model_cost`, streaming dedup, advisor parts, slash-command skills,
OSRC detection and time windows). Python calls the binary once per batch
(`native_compute.prepare_*`) and the two parsers then return the prepared
result for any file that has not changed since.

What stays in Python on purpose, handed to Go as data in a context file:

- **Which rate card a model string maps to.** Python resolves each model
  with the plugin's own pricing code and checks the card against
  `_get_model_cost` on probe vectors before Go may use it. Go only applies the
  formula (same operation order, every product rounded, no fused ops).
- **Installed skills** for `_resolve_installed_skill`.
- **Local time.** A table of UTC offsets built with this interpreter's own
  `time.localtime`, so "local day" matches `datetime.astimezone()` exactly,
  DST changes included.
- **The session topic.** Go returns the first candidate user records and
  Python runs `_extract_topic(_task_user_text(record))` (credential
  redaction stays in one place).

Python details the ports reproduce: `measure.py` re-binds some defaults
(`_price_usage_parts(ttl_split=True)`), `sum()` of floats uses Neumaier
compensation (3.12+), `round(x, 6)` rounds half to even on the exact binary
value, `max(0, x)` returns the int `0`, `astimezone()` rounds the timestamp
to the nearest second, floats are written with `float.__repr__` so they stay
floats, and dict key order is preserved.

JSON is read with `valyala/fastjson` (one reusable parser per worker, so
lines are not turned into maps and garbage): with `encoding/json` maps the
parsers spent 70% of their time decoding and collecting garbage (7 s for
30 days of `turns`; 2.3 s with fastjson). Each line is first checked with
the strict `encoding/json` validator, and duplicate keys resolve to the last
one, as `json.loads` does (fastjson's own `Get` returns the first).

`transcript_product.scan` (skill-listing budget and unused connectors) gets
the same treatment in `product.go`: Go does the per-line work (tag filter,
parse, type checks) and returns, per record that matters, only the values
`scan` reads (timestamp, listing length, delta names and lengths, MCP tool
names and call ids); `scan` replays them through its own logic. 24 s of
parsing for 30 days becomes about 1 s.

Anything outside the shapes Go reproduces exactly (timestamps not written as
`YYYY-MM-DDTHH:MM:SS[.fff](Z|±HH:MM)`, numbers stored as strings, lone
surrogate escapes, integers beyond 2^53, non-string ids, a rate card that
fails its self-check) makes Go report `fallback` for that file and the
original Python code computes it.

### 3. Transcripts over 96 MB (Python only)

Upstream reads these through an incremental SQLite index, and every read
re-encodes each indexed record as a JSON line; a regen reads the same large
transcript many times (one 101 MB session cost about 25 s per regen).
`transcript_stream.open_transcript` now keeps those lines in memory once the
index covers the whole file, for as long as the file's size and mtime stay
the same. The lines are the ones upstream would produce.

### 4. Process table (`toidx procs`)

`toidx procs get-process claude | cim claude | names` prints the same CSV
columns (and row order) the PowerShell pipelines printed, read with
Toolhelp32, `QueryFullProcessImageName`, `NtQueryInformationProcess` and
`GetProcessTimes`. 0.15 s instead of 2-20 s. Paths may differ in letter case
from WMI; the callers only `stat` them, which is case-insensitive on Windows.

### 5. Hook front door (`toidx hook`, Windows)

Every hook event used to start a bash launcher that probes for a Python
(on Windows a `pythonw -c ""` liveness probe on every call, plus a
`TOKEN_OPTIMIZER_PYTHON` probe when set), then `run.py` in one Python, which
starts the handler in a second Python. About 0.7 s before any hook work.

Now `hooks/python-launcher.sh` first runs `native/bin/toidx.exe hook <run.py>
<target> [args]` when that file exists:

- The interpreter is the one `run.py` recorded for its own `sys.executable`
  the last time the launcher ran it (`~/.cache/token-optimizer/native-hook/`,
  keyed by `PATH` and `TOKEN_OPTIMIZER_PYTHON`). No record, or a record that
  no longer fits: toidx exits 75 before reading stdin and the launcher
  carries on exactly as before.
- `hook.go` ports `run.py`'s decisions: host disable switch in
  `settings.json`, consent (with the plugin-data identity check), target path
  rules, the prompt-hook opt-out, a stale `CLAUDE_PLUGIN_ROOT`, the bytecode
  prefix, the child environment and the Claude runtime export. It then starts
  `module_runner.py` directly, detached from any console, with the same
  120 s ceiling: one Python per event instead of two.
- Anything it cannot decide exactly like `run.py` (a `TOKEN_OPTIMIZER_RUNTIME`
  other than `claude`, which Python ignores with a warning, an unusual
  `CLAUDE_CONFIG_DIR`, a config `json` would parse differently, the consent
  backfill that rewrites `config.json`) runs `python run.py` instead.
- `toidx.exe` is built for the Windows GUI subsystem (`-H windowsgui`), like
  `pythonw.exe`, so it never opens a console window.
- The release binary reaches `native/bin/` as a copy made by `native_index`
  with a `toidx.exe.digest` marker; toidx and `native_index` ignore the copy
  once the plugin's Go sources differ from the ones it was built from.

PostToolUse and PostToolUseFailure (both `hooks/posttooluse_runner.py`, on
every tool call) get one more step, in `posttool.go`. toidx reads stdin
itself and, when the runner would certainly do nothing (exit 0, no output, no
writes), exits 0 without starting Python:

- PostToolUse for a tool none of the runner's handlers match (`re.search` of
  Bash, PowerShell, Read, Glob, Grep, Agent, Edit, Write, `mcp__`), an empty
  payload or one without a tool name, when the quality-cache tick is not due
  (`hook_fastpath.skip_posttooluse`: no session id, no
  `quality-cache-<sid>.json`, or one younger than 105 s; Python's limit is
  120 s and it checks later).
- PostToolUseFailure that is not a Bash/PowerShell `Exit code N` error with a
  command (interrupts, timeouts, other tools): the thrash guard never runs.

The rest goes to the native runner (`pt_run.go` and the `pt_*.go` files it
drives), a port of `posttooluse_runner.main` with its handlers, which writes
what Python writes (same SQLite pragmas, statements and transaction shapes,
same spool files, same stdout bytes) without starting Python. It first plans:
it reads the payload, the environment and the files it must look at, writes
nothing, and decides whether every handler the payload needs is one it
reproduces exactly. Only then does it run them, in the runner's order, under
the runner's budgets (2.5 s deadline, fair share per handler, the same stderr
lines; a handler always runs to completion and an overrun is reported
afterwards, which is what Python does on Windows). What Go answers:

| Handler | Go | Python (hand-off) |
|---|---|---|
| `context_intel` | always: activity row, decisions, intel summary (via the spool) | invalid or non-str session id, non-str tool name or Bash command |
| `archive_result` | recovery outputs, media, empty results, results under 4096 characters; 4096+ characters from Read, PowerShell, Agent and other non-MCP tools: archive file and manifest under the session lease (`pt_lease.go`, a port of `hook_runtime.LeaseLock`), the retention pass when due (`pt_cleanup.go`), the `tool_outputs` row, the agent-result opportunity row | 4096+ characters from MCP tools (preview replacement, tripwire, verification), Grep and Glob (`builtin_tool_compress`) and Bash; an MCP call when `MAX_MCP_OUTPUT_TOKENS` may be set; a shell command mentioning `expand` |
| `read_cache --invalidate` | an edited file with no first-read marker (checked read-only first): the edit fingerprint, and when the session has a read-cache row the refresh under the reset-epoch guard, with the delta-mode `cached_content` update (`pt_refresh.go`) | a first-read marker, a missing file, a relative path, an edited file that is not valid UTF-8 in delta mode, a config whose flag values Python would warn about |
| `quality-cache --throttle-only` | tick not due (marker missing or under 115 s) | a due tick (imports `measure.py`), Cowork |
| `bash_compress_hook` | early returns, stdout under 100 characters (thrash guard, coverage row, nudge envelope), `TOKEN_OPTIMIZER_NO_UPDATED_TOOL_OUTPUT` | stdout of 100+ characters (the compression pipeline), `TOKEN_OPTIMIZER_HOLDOUT` |
| PostToolUseFailure | the thrash guard and its `additionalContext` | - |

Everywhere: a configured custom redaction pattern file, `CLAUDE_CONFIG_DIR`
when redaction runs (the status file Python writes), a hosted VM (cloud,
Cowork), a snapshot dir Go cannot resolve exactly, text the Python `re`
layer cannot judge exactly (`pyre.go`: Unicode letters newer than Go's
tables, case-folding specials), lone surrogate escapes and deep nesting go
to Python.

Building blocks: SQLite is `github.com/ncruces/go-sqlite3` (pure Go, the real
SQLite with its file locking and WAL, FTS5 registered per connection), driven
by `pt_sqlite.go`, which reproduces Python `sqlite3`'s legacy transactions
(implicit `BEGIN` before DML, `executescript` commits first) and its exception
classes; regular expressions are `github.com/dlclark/regexp2` behind
`pyre.go`, which translates Python syntax and gives `\w`, `\d`, `\s`, `\b`,
`\Z`, `$`, `.` and `re.I` Python's meaning; `redact.go` is
`credential_patterns.redact_credentials` with the shared test vectors.

Anything else is handed to `module_runner.py` as before, with the bytes toidx
read written to its stdin unchanged (payloads over 1 MiB, or a host that
pauses 0.5 s without closing stdin, are streamed on without a decision). A
decision needs a payload read to EOF that is valid UTF-8 and that
`encoding/json` accepts as an object (last duplicate key wins, as in
`json.loads`). Pins: the no-op step needs the runner, `hook_fastpath.py` and
`hook_io.py` as pinned in `postToolPins`; the native runner needs every
Python module it mirrors (`postToolNativePins`, one git blob id per module,
the quality-tick modules included). A change to any of them makes toidx hand off until the port is
checked and the pin updated (`TestPostToolPins` / `TestPostToolNativePins`
fail meanwhile). `TOKEN_OPTIMIZER_NATIVE_POSTTOOL=0` turns both steps off;
`TOKEN_OPTIMIZER_NATIVE_POSTTOOL_FULL=0` keeps only the no-op step. Each
hand-off of a PostToolUse call to Python appends one `HH:MM:SS reason` line
to `~/.cache/token-optimizer/native-hook/posttool-handoffs-YYYY-MM-DD.log`
(reason codes in `pt_handoff.go` and its callers, e.g. `quality_due`,
`pins`, `bash_holdout`; 30 days kept; best effort, never blocks). If the
child cannot be started after stdin was read, toidx exits 75 and the
launcher's own path then sees an empty payload (a no-op). Known
differences: timestamps and random ids differ by nature; a file row that
appears between the plan's read-only look and the edit run is not refreshed;
the binary grew from 4.4 MB to 11.4 MB (SQLite).

`native/tests/hook_equivalence.py` (run by CI on Windows) runs the same
scenarios through `run.py` and `toidx hook` and compares what the handler
received, and for PostToolUse the exit code, the stdout and the stdin bytes
the runner got. POSIX keeps the launcher: there `run.py` stamps the Stop
hook's parent start time (`process_identity`), which is not ported.

### 6. Hook handlers (Python only)

Not everything belongs in Go: credential redaction is Python `re` with
lookarounds and user-supplied patterns, which Go's engine does not run the
same way, and on Windows starting any extra process (toidx included) costs
as much as the work it would replace. These stay in Python and get cheaper:

- Stop, `credential_patterns.redact_credentials_deep`: each distinct string
  is redacted once per checkpoint (a real one: 17,786 strings, 2,974
  distinct; redaction was 1.6 s of the 2 s Stop).
- Stop, `continuity._capture_git_state`: `native_index.git_head` reads
  `.git` (HEAD, loose refs, `packed-refs`, linked worktrees) instead of
  spawning `git rev-parse`. It runs git as before for anything it cannot
  answer exactly (see the comment above `git_head`). The one difference: on
  Windows it does not reproduce git's "dubious ownership" refusal, so such a
  repository gets a branch label where git gave none.
- UserPromptSubmit, `continuity._topic_token_kept`: words whose characters
  are all below U+0300 skip the per-character Unicode range scan (same
  answer; that scan was most of the 0.9-1.8 s continuity hint).

`tests/test_git_head_fastpath.py` and `tests/test_fork_hook_fastpaths.py`
check them against git and the plain computation.

### 7. Waste detectors (`detect` profile, findings cache)

A regen runs the detectors on the 10 most recent sessions; the five that read
the transcript (retry_churn, tool_cascade, looping, bad_decomposition,
wasteful_thinking) cost about 12 s, and a transcript over the 64 MB preload
cap was read and parsed five times. `detectors/__init__.py` now:

- Keeps their results in `<plugin data>/toidx/detect/findings/`, one JSON
  file per transcript, keyed by path, size, `mtime_ns` and a digest of
  `detectors/*.py` plus the Python version. They read nothing but the
  transcript, so nothing else is in the key; the config detectors (CLAUDE.md,
  settings, MCP state) always run. A result is stored only when all five ran
  to completion over an unchanged file and it survives a JSON round trip with
  its exact types. Entries older than 30 days are pruned.
- Parses, for transcripts over 16 MB, the `detect` projection
  (`native/toidx/detect.go`): only `tool_result`, `assistant` and `user`
  records, reduced to the fields the five read, raw values byte for byte.
  Projections over 64 MB, a missing binary or any error fall back to the
  previous path.

`TOKEN_OPTIMIZER_DETECT_CACHE=0` turns the findings cache off (it is also off
with `TOKEN_OPTIMIZER_NATIVE_INDEX=0`). `tests/test_detect_cache.py` and
`native/toidx/detect_test.go` cover it.

### 8. Counted savings walks (`counted` compute kind)

`_counted_window_summary` walks a session's transcript once per candidate
event, and `counted_subagents.SessionScope` rolls each session up over its
parent and every `subagents/agent-*.jsonl` (`index_results` on each, then a
walk of the sub-agents that hold an event). `native/toidx/counted.go` ports
`counted_subagents.walk` and `index_results` as the `counted` kind of
`toidx compute`: one pass over the raw transcript yields both (they read most
lines, so there is no projection; the result lives in the compute result
cache). `native_index.warm_window` sends the `session`, `turns` and `counted`
jobs of a regen in one binary run (main transcripts as parents, sub-agent
files as sidechains).

`walk` and `index_results` return the prepared result while the file is
unchanged, else keep the Python result in-process per (path, size,
`mtime_ns`, sidechain). Transcripts over 96 MB, read through upstream's
incremental index (which may still be catching up), are never kept. Go falls
back on what it does not reproduce exactly: timestamps outside
`YYYY-MM-DDTHH:MM:SS...` (strptime also takes one-digit fields and Unicode
digits), bool or huge usage values, non-string tool ids, lone surrogates,
`NaN`, non-ASCII digits near an archive pointer (Python's `\d`). A marker
whose size is only commas makes Python raise; Go then returns no markers and
Python walks that file itself when it collects them. `native/toidx/counted_test.go`,
`tests/test_counted_walk_memo.py` and `native/tests/counted_equivalence.py`
cover it.

### Fallbacks and switches

Everything is fail-open: no binary, a stale projection, a file that changed
since it was prepared or any error means the upstream code path runs
unchanged.

- `TOKEN_OPTIMIZER_NATIVE_INDEX=0` disables every native path.
- `TOKEN_OPTIMIZER_NATIVE_COMPUTE=0` disables only the native parsers.
- `TOKEN_OPTIMIZER_TOIDX=<path>` points at a binary elsewhere.
- `TOKEN_OPTIMIZER_NATIVE_DOWNLOAD=0` never downloads the release binary.
- `TOKEN_OPTIMIZER_NATIVE_HOOK=0` keeps the hook launcher on its own path.
- `TOKEN_OPTIMIZER_NATIVE_POSTTOOL=0` keeps the front door but always starts
  the PostToolUse runner.

## Distribution

No binary is committed. `native_index.binary()` uses, in order:

1. `TOKEN_OPTIMIZER_TOIDX`, if set.
2. A local build, `native/bin/toidx.exe` or `native/bin/toidx` (git-ignored).
3. The release binary pinned by `native/toidx.lock.json`, from
   `<plugin data>/toidx/bin/<tag>/<asset>`.

When 3 is missing, the plugin starts `scripts/toidx_fetch.py` detached and
keeps running its Python paths. The fetcher downloads
`https://github.com/vbassov/token-optimizer-native-mixed/releases/download/<tag>/<asset>`
and installs it only if its SHA-256 equals the one in the lock file; after a
failure it waits a day before trying again.

The lock also holds a digest of the Go sources (`native_index.source_digest()`:
`native/toidx/*.go`, `go.mod`, `go.sum`, line endings normalized). A
downloaded binary is used only while that digest matches the sources the
plugin ships, so a binary built from other code never runs, even in the
minutes between a Go change and its release.

Releases are automatic: `.github/workflows/native-release.yml` runs when
`native/toidx/**` changes on main. It names the release `toidx-<digest[:12]>`,
cross-compiles six binaries (Windows, Linux and macOS; amd64 and arm64),
attaches them with `SHA256SUMS`, and commits the new lock file to main.

## Build (local)

Requires Go 1.24+ (see `go.mod`); `go build` fetches fastjson, pinned in
`go.sum`. From the repo root:

```powershell
cd native/toidx; go build -trimpath -ldflags="-s -w -H windowsgui" -o ../bin/toidx.exe .
```

`go test ./...` runs the hook front door's unit tests.

On macOS/Linux build `../bin/toidx`. A local build always wins over the
release binary.

## Verify

```powershell
python native/tests/equivalence.py 30
python native/tests/compute_equivalence.py 30
python native/tests/product_equivalence.py 30
python native/tests/counted_equivalence.py 30
python native/tests/compare_dashboard.py
```

- `equivalence.py`: every projected reader against the raw reader.
- `compute_equivalence.py`: the native parsers against the untouched Python
  parsers reading raw files, for whole files and two time windows, with
  strict equality (types such as `0` vs `0.0`, and dict key order).
- `product_equivalence.py`: `transcript_product.scan` native against
  upstream, for the whole window and each session alone.
- `counted_equivalence.py`: `counted_subagents.walk` (with and without
  markers) and `index_results` native against Python for every parent and
  sub-agent file, then `SessionScope` per counted session and the 7-day
  `_counted_window_summary`, native off vs on.
- `compare_dashboard.py`: the whole dashboard data, native off vs on (values
  that move between two runs, such as timestamps and live sessions, differ).

Transcripts of sessions that are running while a test runs can differ
between the two reads; the tests retry those.

## Changes from upstream

Native layer:

- `native/` (new): Go source, binary, tests, this README.
- `_measure/native_index.py` (new): projection cache client, binary lookup
  and download trigger.
- `scripts/toidx_fetch.py` (new): hash-checked release download.
- `hooks/python-launcher.sh`: tries `toidx hook` first (Windows).
- `native/toidx/hook.go`: no Codex checks (`CODEX_HOME`, `~/.codex/plugins`);
  the runtime is always Claude Code, as in `runtime_env.detect_runtime`.
- `native/toidx/posttool.go` (new): `toidx hook` answers the certain no-op
  PostToolUse / PostToolUseFailure calls itself and feeds the stdin it read
  to the runner otherwise (no Python change).
- `native/toidx/pt_*.go`, `pyre.go`, `redact.go` (new): the PostToolUse
  runner in Go (context_intel, archive_result for small results,
  read_cache invalidate without a row, the quality gate, the thrash guard,
  bash_compress for short output, PostToolUseFailure), pinned per Python
  module; no Python change. `go.mod` adds `ncruces/go-sqlite3`,
  `dlclark/regexp2` and `golang.org/x/sys`.
- `native/tests/hook_equivalence.py`: PostToolUse scenarios compare Python
  and Go on stdout, exit code and the resulting database rows and files;
  `native/tests/posttool_replay.py` (new) replays payloads rebuilt from
  transcripts through both.
- `hooks/run.py`: records its interpreter for `toidx hook` (Windows).
- `PRIVACY.md`: the one network request (the binary download).
- `_measure/native_compute.py` (new): native parser client (context, jobs, results).
- `_measure/sessions.py`: both parsers return prepared native results; their
  Python paths read the `turns` / `session` projections.
- `_measure/dashboard.py`: one batch prepare at the start of a regen.
- `_measure/cache_policy.py`: `_get_cache_ttl_waste` prepares `turns` for the
  files `ttl_file_memo` has not summarized yet.
- `_measure/weekly_activity.py`: `price` prepares its windowed pass.
- `_measure/transcript_product.py`: `scan` replays native events, else reads
  the `product` projection.
- `_measure/transcript_stream.py`: `open_transcript` keeps the lines of a
  fully indexed large transcript.
- `_measure/nudge_followthrough.py`: `_rows` reads `nudge`.
- `_measure/daemon.py`: `_native_procs_csv` replaces the three PowerShell calls.
- `native/toidx/compute_cache.go`: `toidx compute` keeps ok results on disk,
  keyed by binary + job + the ctx parts the kind reads as a whole (none for
  `counted` / `product`, skills for `session`) and named by the source's size
  and mtime (`TOIDX_COMPUTE_CACHE=0` turns it off). Price cards and the
  time-zone table are not in the key: each entry records the cards it priced
  with and the table entries over the seconds it converted, and is served
  while the current ctx gives the same ones. So a new model string (the cold
  run's `need_models` rounds rewrite the ctx) or the table's daily end move
  no longer re-runs every job on the next regen.
- `_measure/native_compute.py`: the Codex-path check resolves each directory
  once instead of three paths per file.
- `_measure/nudge_followthrough.py`: `resolve` returns before indexing when no
  event is pending. `lean_resume_carry.py`: each event is scored once per key
  (the key holds the compaction sizes the score reads, so every merged-savings
  window shares it), and scores are kept next to trends.db per transcript
  state, code digest and the resolver's recorded answers;
  `lean_resume_threshold._scan` is kept per file state
  (`TOKEN_OPTIMIZER_LEAN_SCORE_CACHE=0` turns the disk part off).
- `_measure/audit.py` (coach) and `_measure/savings.py` (`_counted_window_summary`):
  recent / in-window transcripts that changed after the regen's batch are
  re-sent to `toidx compute` (`native_compute.refresh_session` /
  `refresh_counted`, only when they add up to 4 MB); `_extract_costly_prompts`
  is kept per file state (`TOKEN_OPTIMIZER_COACH_PROMPT_CACHE=0`).
- `_measure/savings.py`: the build memo's sub-results no longer key on
  `skip_comparison` (only the merged view reads it), the weekly overage window
  skips the before/after comparison it never reads, and
  `structural_value.load_requests` reads one window's claims once per build.
- `_measure/cache_policy.py`: `coach` warms the native parsers for 30 days
  first (`native_index.warm_window`), as a dashboard regen does.
- `detectors/`: `run_all_detectors` parses a transcript once (up to 64 MB)
  for the five transcript detectors instead of once per detector.
- `detectors/`: the five transcript detectors' results are cached on disk per
  transcript stat and detector sources ("Waste detectors" above).
- `native/toidx/detect.go`: `detect` projection profile; `detectors/` reads it
  for transcripts over 16 MB.
- `credential_patterns.py`, `_measure/continuity.py`: the hook shortcuts of
  "Hook handlers" above (`native_index.git_head` holds the `.git` reader).
- `native/toidx/counted.go`: `counted` compute kind; `_measure/counted_subagents.py`:
  `walk` / `index_results` return it or an in-process memo ("Counted savings
  walks" above); `native_index.warm_window` prepares all kinds in one run.
- `_measure/savings.py`: `build_memo`, entered by `generate_standalone_dashboard`
  around the savings card and the runway: `_get_merged_savings`,
  `_get_savings_summary` and the model-routing recipe are computed once per
  argument set per build and handed out as deep copies (a regen computed
  `_get_merged_savings(days=30)` twice and the summary twice per merged call).
  Off with `TOKEN_OPTIMIZER_BUILD_MEMO=0` or `TOKEN_OPTIMIZER_NATIVE_INDEX=0`;
  `tests/test_savings_build_memo.py`.

Packaging (Claude Code only):

- Removed: the Codex, Cowork, OpenCode, OpenClaw, Pi, VS Code, Copilot,
  Cursor, Devin, Hermes and Antigravity adapters and mirrors, the docs site,
  npm packaging, release signing and `install.sh`. The Python code under
  `skills/` that serves other runtimes is untouched (it is inert here).
- `.claude-plugin/`: own marketplace `token-optimizer-native-mixed`.
- `README.md`: this edition's header, install and credits.
- `.github/workflows/`: `tests.yml` (pytest on Linux and Windows),
  `native.yml` (gofmt, vet and build of `toidx` on the three platforms),
  `native-release.yml` (releases the binaries and pins them),
  `refresh-prices.yml` (daily price refresh as a review PR). Upstream's
  `file-size.yml` line limit (and `scripts/check_file_size.py`,
  `.file-size-allow`) is removed.
- `scripts/refresh_prices.py`: writes only `prices.json`.
- Removed: upstream's `measure.py` split tooling (`scripts/measure_split*`,
  `scripts/check_measure_split*.py`, `scripts/split_lanes/`,
  `scripts/split_verify/` and the tests that exercised it). The symbol
  resolver and manifest the tests still read live in `tests/helpers/`.

## Taking changes from upstream

Upstream is not followed automatically. To bring in a change:

```powershell
git fetch upstream
git merge upstream/main
git rm -rq --ignore-unmatch plugins cowork opencode openclaw pi vscode-extension docs-site packaging
git commit
python native/tests/equivalence.py 30
python native/tests/compute_equivalence.py 30
python native/tests/product_equivalence.py 30
```

Upstream changes to removed folders come back as modify/delete conflicts;
resolve them by removing the files again. When upstream changes a
ported function, port the change to the matching Go file; when it changes
what a reader reads, update its projection profile in `main.go`, bump
`formatVersion` there and `FORMAT_VERSION` in `native_index.py`, rebuild and
rerun the tests. Check `measure.py` for re-bound defaults
(`_measure_compat.bind(..., defaults=...)`) of any function you port.
