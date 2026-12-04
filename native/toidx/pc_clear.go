package main

// pc_clear.go: `read_cache.py --clear --quiet` (PreCompact, CwdChanged):
// read_cache.main() reads the hook payload, takes `agent_id or session_id` as
// the session and calls handle_clear(session, quiet=True):
//
//   - the session's SessionStore: DELETE FROM file_reads, reset_epoch + 1, in
//     one transaction (store.clear_file_entries);
//   - the legacy per-session cache <snap>/read-cache/<id>.json, if present;
//   - the decisions log <snap>/read-cache/decisions/<id>.jsonl, if present
//     (_decisions_log_path creates the decisions directory first).
//
// A payload without a session id means session "all" (every session's read
// cache and the old session stores are wiped); that manual-CLI case and any id
// the store would sanitize into another name go to Python.

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

var pcClearSafeID = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// pcClearJob is a decided clear.
type pcClearJob struct {
	snap string
	sid  string
}

func pcClearNativeTo(in map[string]any, _, _ io.Writer) bool {
	j, ok := pcPlanClear(in)
	if !ok {
		return false
	}
	func() {
		defer func() { _ = recover() }() // past the plan nothing can be handed off any more
		j.run()
	}()
	return true
}

// pcSessionOf is str(hook_input.get("agent_id") or hook_input.get("session_id") or "").strip().
func pcSessionOf(in map[string]any) (string, bool) {
	key := "session_id"
	if pyTruthy(in["agent_id"]) {
		key = "agent_id"
	}
	s, exact := pyStrOrEmpty(in, key)
	if !exact {
		return "", false
	}
	return pyStrip(s), true
}

func pcPlanClear(in map[string]any) (*pcClearJob, bool) {
	sid, ok := pcSessionOf(in)
	if !ok {
		ptHandOff("session_type")
		return nil, false
	}
	if sid == "" || sid == "all" {
		ptHandOff("clear_all") // the whole read cache and cleanup_old_stores
		return nil, false
	}
	if !ptSessionIDOK(sid) {
		ptHandOff("session_id") // SessionStore would sanitize it into another name
		return nil, false
	}
	if !ptLocalHost() {
		ptHandOff("not_local")
		return nil, false
	}
	snap, ok := ptSnapshotDir()
	if !ok {
		ptHandOff("snap_dir")
		return nil, false
	}
	return &pcClearJob{snap: snap, sid: sid}, true
}

// run is handle_clear(sid, quiet=True). A failure stops it where Python's
// exception would.
func (j *pcClearJob) run() {
	if !j.clearFileReads() {
		return
	}
	cacheDir := filepath.Join(j.snap, "read-cache")
	safe := pcClearSafeID.ReplaceAllString(j.sid, "")
	if safe == "" {
		safe = "unknown"
	}
	if err := os.Remove(filepath.Join(cacheDir, safe+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
	decisions := filepath.Join(cacheDir, "decisions")
	if err := pyMkdir(decisions, 0o700); err != nil {
		return
	}
	_ = os.Remove(filepath.Join(decisions, safe+".jsonl"))
}

// clearFileReads is SessionStore.clear_file_entries(): false when the store
// refused (busy, unreadable), as Python's uncaught OperationalError.
func (j *pcClearJob) clearFileReads() bool {
	s := newPtStore(j.snap, j.sid)
	defer s.close()
	db, err := s.connect()
	if err != nil {
		return false
	}
	if _, err := db.exec("DELETE FROM file_reads"); err != nil {
		_ = db.rollback()
		return false
	}
	if _, err := db.exec("INSERT INTO session_meta (key, value) VALUES ('reset_epoch', '1') " +
		"ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)"); err != nil {
		_ = db.rollback()
		return false
	}
	if err := db.commit(); err != nil {
		_ = db.rollback()
		return false
	}
	return true
}
