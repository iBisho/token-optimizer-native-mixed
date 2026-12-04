package main

// ss_budget.go: the "setup-budget observation" subcommand of the SessionStart
// runner (hooks/sessionstart_runner.py _observe_setup_budget):
// setup_budget_monitor.observe_hook(hook_input, measure.TRENDS_DB)
// (skills/token-optimizer/scripts/_measure/setup_budget_monitor.py 18-94) with
// structural_ledger.encode_project (_measure/structural_ledger.py 59).
//
// One row per SessionStart in trends.db's setup_budget_observations: the
// session, the encoded project, the transcript path, the
// SLASH_COMMAND_TOOL_CHAR_BUDGET value (int or NULL) and the UTC time. A
// missing trends.db is never created.

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// ssBudgetSchema is setup_budget_monitor._SCHEMA, byte for byte (sqlite_master
// keeps the text).
const ssBudgetSchema = "CREATE TABLE IF NOT EXISTS setup_budget_observations (\n" +
	" event_id TEXT PRIMARY KEY, session_id TEXT NOT NULL, project TEXT NOT NULL,\n" +
	" transcript_path TEXT NOT NULL, budget INTEGER, observed_at TEXT NOT NULL\n" +
	")"

func init() { ssStepObserveBudget = ssObserveBudget }

// ssObserveBudget is observe_hook(hook_input, TRENDS_DB) (its return value is
// not used by the runner).
func ssObserveBudget(c *ssCtx) {
	e := c.env
	remote, _ := e.env("CLAUDE_CODE_REMOTE")
	switch strings.ToLower(remote) {
	case "1", "true", "yes", "on":
		return
	}
	cwd, ok1 := c.in["cwd"].(string)
	transcript, ok2 := c.in["transcript_path"].(string)
	if !ok1 || !ssPyIsAbs(cwd) || !ok2 || !ssPyIsAbs(transcript) {
		return
	}
	dbPath, ok := e.trendsDB()
	if !ok {
		ptQFail("trends.db path this port cannot resolve")
	}
	if !isFileFollow(dbPath) {
		return
	}
	observedAt := ptQUTCISO(time.Now())
	ssBudgetRecord(e, dbPath, c.in["session_id"], ssEncodeProject(cwd), transcript, observedAt)
}

// ssPyIsAbs is os.path.isabs on Windows for the shapes every Python version
// agrees on: "X:\..." / "X:/..." is absolute, a path with no leading
// separator is not. A leading separator (rooted or UNC) is refused: 3.13
// changed that answer.
func ssPyIsAbs(s string) bool {
	var r [3]rune
	n := 0
	for _, c := range s {
		if n == 3 {
			break
		}
		if c == '/' {
			c = '\\'
		}
		r[n] = c
		n++
	}
	if n > 0 && r[0] == '\\' {
		ptQFail("os.path.isabs of a rooted or UNC path")
	}
	return n == 3 && r[1] == ':' && r[2] == '\\'
}

// ssEncodeProject is structural_ledger.encode_project: every code point
// outside [A-Za-z0-9] becomes "-".
func ssEncodeProject(p string) string {
	var b strings.Builder
	for _, r := range p {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// ssBudgetValue is record's budget: int(value) for a str, None when unset,
// unparseable or negative.
func ssBudgetValue(e *ptQEnv) any {
	raw, set := e.env("SLASH_COMMAND_TOOL_CHAR_BUDGET")
	if !set {
		return nil
	}
	n, valid, sure := pyIntStr(raw)
	if !sure {
		// Non-ASCII digits, or an int beyond int64 (Python's INSERT then raises
		// OverflowError, which observe_hook does not catch).
		ptQFail("SLASH_COMMAND_TOOL_CHAR_BUDGET that int() may read differently")
	}
	if !valid || n < 0 {
		return nil
	}
	return n
}

// ssBudgetRecord is record(conn, ...) inside sqlite3.connect(db, timeout=0.05);
// every sqlite3.Error is swallowed (the with block rolls back).
func ssBudgetRecord(e *ptQEnv, dbPath string, sidAny any, project, transcript, observedAt string) {
	sid, isStr := sidAny.(string)
	if !isStr || sid == "" || project == "" || transcript == "" {
		return
	}
	if pyStrLen(sid) > 256 || pyStrLen(project) > 2048 || pyStrLen(transcript) > 4096 {
		return
	}
	budget := ssBudgetValue(e)
	budgetJSON := "null"
	if n, ok := budget.(int64); ok {
		budgetJSON = itoa64(n)
	}
	// json.dumps([...], separators=(",", ":")), ensure_ascii on.
	identity := "[" + pyDumps(sid, true, false) + "," + pyDumps(project, true, false) + "," +
		pyDumps(transcript, true, false) + "," + budgetJSON + "," + pyDumps(observedAt, true, false) + "]"
	sum := sha256.Sum256([]byte(identity))
	eventID := hex.EncodeToString(sum[:])

	db, err := pyConnect(dbPath, 50*time.Millisecond, false)
	if err != nil {
		return
	}
	defer db.close()
	if _, err := db.exec(ssBudgetSchema); err != nil {
		_ = db.rollback()
		return
	}
	if _, err := db.exec("INSERT OR IGNORE INTO setup_budget_observations VALUES (?,?,?,?,?,?)",
		eventID, sid, project, transcript, budget, observedAt); err != nil {
		_ = db.rollback()
		return
	}
	if err := db.commit(); err != nil {
		_ = db.rollback()
	}
	// The read-back SELECT only shapes the return value, which nobody reads.
}
