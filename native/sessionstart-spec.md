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

_Filled in as the steps land: each entry names the reason code, the Python function it falls into
and when it triggers._

## Ported Python quirks

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| `--once-mark` writes the marker on every SessionStart without checking it (resume and compact keep the session id, so a check would suppress the second start) | `_mark_ran_this_session` | `ssCtx.markRan` | The UserPromptSubmit copies read these markers. |
| A `source` that is present but not `"startup"` (including `null`) skips the new-session pointer: the raw value is compared, not `str(...)` | `_sub_compact_restore_new_session` | `ssStepNewSession` | Same decision as Python. |
| `is_compact` is truthy in the Python sense (`"no"`, `[0]`, `2` are all true) | `_is_compact_start` | `ssCtx.isCompactStart` (`pyTruthy`) | Same decision as Python. |
| The envelope event is always `SessionStart`: `_envelope_event` returns the payload's event only when it already equals `SessionStart` | `_envelope_event` | `ssEvent` | A payload with another event name still gets the SessionStart envelope. |
