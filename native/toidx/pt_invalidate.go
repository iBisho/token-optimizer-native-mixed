package main

// pt_invalidate.go: read_cache.handle_invalidate for an edit to a file this
// session has no read-cache row and no first-read marker for (the common
// case): the edit fingerprint goes through the spool and nothing else is
// written. A file with a row (the refresh path) or a marker, a missing file
// or a path this port cannot resolve exactly goes to Python
// (posttool-spec.md section 5).

import (
	"os"
	"time"
)

type ptInvalidateJob struct {
	sid      string
	filePath string
	refresh  *ptRefreshJob // nil: no row expected and no refresh plan
}

// ptInvalidatePlan: job=nil with ok=true means the handler returns at once.
func ptInvalidatePlan(in map[string]any, snap string) (*ptInvalidateJob, bool) {
	if len(in) == 0 {
		return nil, true
	}
	tool, _ := in["tool_name"].(string)
	switch tool {
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
	default:
		return nil, true
	}
	tiV, present := in["tool_input"]
	if !present {
		return nil, true // {}.get("file_path", "") -> ""
	}
	ti, ok := tiV.(map[string]any)
	if !ok {
		return nil, false // AttributeError: the handler fails with a traceback
	}
	rawV := ti["file_path"]
	if !pyTruthy(rawV) {
		return nil, true
	}
	raw, ok := rawV.(string)
	if !ok {
		return nil, false
	}
	filePath, ok := ptResolveExisting(raw)
	if !ok {
		ptHandOff("edit_path")
		return nil, false
	}
	sid := "unknown"
	for _, k := range []string{"agent_id", "session_id"} {
		if v := in[k]; pyTruthy(v) {
			s, ok := v.(string)
			if !ok {
				return nil, false
			}
			sid = s
			break
		}
	}
	if !ptSessionIDOK(sid) {
		return nil, false
	}
	red, ok := redactCredentials(filePath, false)
	if !ok {
		return nil, false
	}
	// The read-only look: a first-read marker goes to Python; a row means the
	// refresh path, whose uncertain parts are checked now.
	job := &ptInvalidateJob{sid: sid, filePath: filePath}
	dbPath := newPtStore(snap, sid).dbPath
	if db, exists := pyConnectRO(dbPath, 50*time.Millisecond); exists {
		defer db.close()
		row, err := db.queryRow("SELECT 1 FROM file_reads WHERE file_path = ?", filePath)
		if err != nil {
			return nil, false
		}
		if row != nil {
			rj, ok := ptRefreshPlan(filePath)
			if !ok {
				ptHandOff("edit_refresh")
				return nil, false
			}
			job.refresh = rj
		}
		for _, kind := range []string{"shadow_fr:", "active_fr:"} {
			row, err := db.queryRow("SELECT value FROM session_meta WHERE key = ?", kind+red)
			if err != nil || (row != nil && ptColTruthy(row[0])) {
				if err == nil {
					ptHandOff("edit_first_read_marker")
				}
				return nil, false
			}
		}
	} else if isFileFollow(dbPath) {
		return nil, false
	}
	return job, true
}

func (j *ptInvalidateJob) run(r *ptRun) {
	if j == nil {
		return
	}
	s := newPtStore(r.snap, j.sid)
	defer s.close()
	// snapshot_reset_epoch: get_reset_epoch() or "unavailable" (nil).
	var epoch *int64
	if v, present, err := s.getMeta("reset_epoch"); err == nil {
		var n int64
		if present && v != nil {
			if x, ok := pyColInt(v); ok {
				n = x
			}
		}
		epoch = &n
	}
	_ = s.enqueue(pyObj{{"kind", "file_edit"}, {"fingerprint", ptSHA256Hex(j.filePath)}})
	// _resolve_first_read_shadow_on_edit: two redactions of the path and two
	// marker reads, both empty (checked by the plan).
	r.redactStatus()
	db, err := s.connect()
	if err != nil {
		return
	}
	purge := func() {
		_, _ = db.exec("DELETE FROM file_reads WHERE file_path = ?", j.filePath)
		_ = db.commit()
		_, _ = db.exec("DELETE FROM cached_content WHERE file_path = ?", j.filePath)
		_ = db.commit()
	}
	row, err := db.queryRowMap("SELECT * FROM file_reads WHERE file_path = ?", j.filePath)
	if err != nil {
		purge()
		return
	}
	if _, err := os.Stat(j.filePath); err != nil {
		purge() // the file vanished: Python purges both rows
		return
	}
	if row == nil {
		return // never read before: the first read will cache it
	}
	if j.refresh == nil {
		return // not planned (see ptInvalidatePlan): left as it was
	}
	j.refresh.run(s, db, j.filePath, row, epoch)
}
