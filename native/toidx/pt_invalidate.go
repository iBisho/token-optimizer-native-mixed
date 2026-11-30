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
	// The read-only look: any row or marker means the refresh path.
	dbPath := newPtStore(snap, sid).dbPath
	if db, exists := pyConnectRO(dbPath, 50*time.Millisecond); exists {
		defer db.close()
		row, err := db.queryRow("SELECT 1 FROM file_reads WHERE file_path = ?", filePath)
		if err != nil || row != nil {
			return nil, false
		}
		for _, kind := range []string{"shadow_fr:", "active_fr:"} {
			row, err := db.queryRow("SELECT value FROM session_meta WHERE key = ?", kind+red)
			if err != nil || (row != nil && ptColTruthy(row[0])) {
				return nil, false
			}
		}
	} else if isFileFollow(dbPath) {
		return nil, false
	}
	return &ptInvalidateJob{sid: sid, filePath: filePath}, true
}

func (j *ptInvalidateJob) run(r *ptRun) {
	if j == nil {
		return
	}
	s := newPtStore(r.snap, j.sid)
	defer s.close()
	// snapshot_reset_epoch: get_meta("reset_epoch") (opens the store).
	_, _, _ = s.getMeta("reset_epoch")
	_ = s.enqueue(pyObj{{"kind", "file_edit"}, {"fingerprint", ptSHA256Hex(j.filePath)}})
	// _resolve_first_read_shadow_on_edit: two redactions of the path and two
	// marker reads, both empty (checked by the plan).
	r.redactStatus()
	// get_file_entry -> None; os.stat succeeds; existing is None: return.
	if _, err := os.Stat(j.filePath); err != nil {
		// The file vanished after the plan: Python purges both rows.
		if db, err := s.connect(); err == nil {
			_, _ = db.exec("DELETE FROM file_reads WHERE file_path = ?", j.filePath)
			_ = db.commit()
			_, _ = db.exec("DELETE FROM cached_content WHERE file_path = ?", j.filePath)
			_ = db.commit()
		}
	}
}
