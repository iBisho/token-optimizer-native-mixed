package main

// prr_hint.go: SessionStore.claim_hint_follow and the "hint->read" savings row
// read_cache.handle_read logs for it (read_cache.py 1469-1479, session_store.py
// 923). A proactive hint (RECOVERED block) queued a hint_serves row per file it
// named; the first Read of such a file within 4 hours credits the hint once:
//
//	UPDATE hint_serves SET credited = 1 WHERE file_path IN (normalized, raw)
//	  AND credited = 0 AND served_at >= now - 4h
//
// and, when that changed a row, one savings_events row of 5000 estimated
// tokens ("hint_followed"). The plan only looks at rows of THIS file: a row for
// another file leaves the read untouched (the old port handed off every read
// while any hint was pending).

const (
	prrHintFollowMaxAge    = 4 * 60 * 60 // HINT_FOLLOW_MAX_AGE_SECONDS
	prrHintFollowAvoidedTk = 5000        // _HINT_FOLLOW_AVOIDED_TOKENS
)

// prrHintClaim is a decided claim_hint_follow for this read.
type prrHintClaim struct {
	keys []string
	sav  *prrSavings
}

// prrHintMatch says whether an uncredited, fresh hint_serves row names this
// file (the normalized path or the raw one). anyRow is the caller's cheap
// "is any row uncredited and fresh" probe: without one, nothing is looked up
// and no path is normalized. ok=false hands the read off.
func prrHintMatch(db *pyDB, filePath string, anyRow bool) (hit bool, keys []string, ok bool) {
	if !anyRow {
		return false, nil, true
	}
	norm, ok := prrTry(func() string { return upsNormalizeHintPath(filePath) })
	if !ok {
		return false, nil, false
	}
	keys = []string{norm, filePath}
	row, err := db.queryRow("SELECT 1 FROM hint_serves WHERE file_path IN (?, ?) AND credited = 0 AND served_at >= ? LIMIT 1",
		norm, filePath, ptNow()-prrHintFollowMaxAge)
	if err != nil && !prrNoTable(err) {
		return false, nil, false
	}
	return row != nil, keys, true
}

// prrPlanHint plans the savings row of a matched claim; false = hand off.
func prrPlanHint(job *prrJob, view *prrView, filePath string) bool {
	sv, ok := prrPlanSavings("hint_followed", prrHintFollowAvoidedTk, job.sid, "hint->read: "+prrBaseName(filePath))
	if !ok {
		return false
	}
	job.hint = &prrHintClaim{keys: view.hintKeys, sav: sv}
	return true
}

// run is claim_hint_follow plus the savings row; every failure is swallowed
// (the caller wraps it in try/except Exception: pass).
func (h *prrHintClaim) run(snap string, db *pyDB) {
	if h == nil {
		return
	}
	fresh := ptNow() - prrHintFollowMaxAge
	row, err := db.queryRow("SELECT 1 FROM hint_serves WHERE file_path IN (?, ?) AND credited = 0 AND served_at >= ? LIMIT 1",
		h.keys[0], h.keys[1], fresh)
	if err != nil || row == nil {
		return
	}
	n, err := db.exec("UPDATE hint_serves SET credited = 1 WHERE file_path IN (?, ?) AND credited = 0 AND served_at >= ?",
		h.keys[0], h.keys[1], fresh)
	if err != nil {
		_ = db.rollback()
		return
	}
	if err := db.commit(); err != nil {
		_ = db.rollback()
		return
	}
	if n > 0 {
		h.sav.write(snap)
	}
}
