package main

// pt_invalidate.go: read_cache.handle_invalidate for an edit to a file this
// session has no read-cache row and no first-read marker for (the common
// case): the edit fingerprint goes through the spool and nothing else is
// written. A first-read marker is resolved here when its outcome is exactly
// reproducible (pt_invalidate_marker.go). A file with a row whose refresh is
// not planned, a marker this port cannot judge, a missing file or a path it
// cannot resolve exactly goes to Python (posttool-spec.md section 5).

import (
	"os"
	"time"
)

type ptInvalidateJob struct {
	sid      string
	filePath string
	refresh  *ptRefreshJob // nil: no row expected and no refresh plan
	markers  []ptMarkerJob // first-read markers this edit resolves, in Python's order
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
		// A first-read marker is resolved natively (pt_invalidate_marker.go) when
		// its Python outcome is exactly reproducible, else the edit goes to Python.
		language := func() (string, bool) { return ptStructureLanguage(filePath) }
		for _, mk := range ptMarkerKinds {
			key := mk.kind + ":" + red
			row, err := db.queryRow("SELECT value FROM session_meta WHERE key = ?", key)
			if err != nil {
				return nil, false
			}
			if row == nil {
				continue
			}
			out, ok := ptPlanMarker(row[0], language)
			if !ok || (out.action == ptMarkerResolve && !ptCompressionLogSure()) {
				ptHandOff("edit_first_read_marker")
				return nil, false
			}
			if out.action != ptMarkerNothing {
				if _, ok := redactCredentials(sid, false); !ok {
					ptHandOff("edit_first_read_marker")
					return nil, false
				}
				job.markers = append(job.markers, ptMarkerJob{key: key, tier: mk.tier, detail: mk.detail})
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
	// _resolve_first_read_shadow_on_edit: two redactions of the path, then the
	// shadow and the active marker (pt_invalidate_marker.go).
	r.redactStatus()
	db, err := s.connect()
	if err != nil {
		return
	}
	j.resolveMarkers(r, s, db)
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
