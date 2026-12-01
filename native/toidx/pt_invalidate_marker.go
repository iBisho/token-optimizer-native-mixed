package main

// pt_invalidate_marker.go: read_cache._resolve_first_read_shadow_on_edit and
// _resolve_first_read_marker, the first-read ledger markers an edit resolves.
//
// A shadow_fr:/active_fr: marker (session_meta, keyed by the redacted resolved
// path) is armed on the first read of a big source file. The first edit of that
// file afterwards emits one first_read_edit_followup compression_events row
// (the cohort edit-rate numerator) and marks the marker resolved. A corrupt
// marker is cleared instead. Anything whose Python outcome this port cannot
// state exactly (a non-str marker value, a marker field that is not a str, JSON
// it cannot judge, a redaction it is not sure of) hands the whole edit off.

import (
	"errors"
	"unicode/utf8"
)

const ptFirstReadEditFollowup = "first_read_edit_followup"

// ptMarkerKinds is the order _resolve_first_read_shadow_on_edit walks them in.
var ptMarkerKinds = []struct{ kind, tier, detail string }{
	{"shadow_fr", "opportunity", "shadow first-read followed by edit"},
	{"active_fr", "measured", "active first-read skeleton followed by edit"},
}

type ptMarkerAction int

const (
	ptMarkerNothing ptMarkerAction = iota
	ptMarkerClear                  // corrupt JSON: set_meta(key, "")
	ptMarkerResolve                // log the follow-up, then set_meta(key, newValue)
)

type ptMarkerOutcome struct {
	action   ptMarkerAction
	pattern  string // the follow-up's command_pattern: lang|band, or bare lang
	newValue string // json.dumps of the marker with resolved = 1
}

// ptMarkerJob is one marker found by the plan; run reads it again, as Python
// does when it gets to it.
type ptMarkerJob struct {
	key, tier, detail string
}

// ptPlanMarker is _resolve_first_read_marker's decision for the stored value
// raw (None when the key has no row). language is detect_structure_language of
// the edited path, asked only when the marker has no lang of its own.
// ok=false: not exactly reproducible here.
func ptPlanMarker(raw any, language func() (string, bool)) (ptMarkerOutcome, bool) {
	var text string
	switch x := raw.(type) {
	case nil:
		return ptMarkerOutcome{}, true
	case string:
		if x == "" {
			return ptMarkerOutcome{}, true // `if not raw: return`
		}
		if !utf8.ValidString(x) {
			return ptMarkerOutcome{}, false // fetchone raises: the whole read is swallowed
		}
		text = x
	default:
		if !ptColTruthy(raw) {
			return ptMarkerOutcome{}, true
		}
		return ptMarkerOutcome{}, false // json.loads(int/bytes): TypeError or a decode
	}
	v, err := pyJSONLoads(text)
	if err != nil {
		if errors.Is(err, errPyJSONDecode) {
			return ptMarkerOutcome{action: ptMarkerClear}, true
		}
		return ptMarkerOutcome{}, false
	}
	data, isDict := v.(pyObj)
	if !isDict {
		return ptMarkerOutcome{}, true // data.get raises AttributeError: swallowed, nothing written
	}
	if res, _ := pyObjGet(data, "resolved"); pyTruthyAny(res) {
		return ptMarkerOutcome{}, true
	}
	lang := ""
	if lv, _ := pyObjGet(data, "lang"); pyTruthyAny(lv) {
		s, ok := lv.(string)
		if !ok {
			return ptMarkerOutcome{}, false
		}
		lang = s
	} else {
		l, ok := language()
		if !ok {
			return ptMarkerOutcome{}, false
		}
		lang = l
	}
	pattern := lang
	if bv, _ := pyObjGet(data, "band"); pyTruthyAny(bv) {
		s, ok := bv.(string)
		if !ok {
			return ptMarkerOutcome{}, false
		}
		pattern = lang + "|" + s
	}
	// log_compression_event redacts the pattern; a refusal would turn the whole
	// row into "unknown"/NULL columns, which the plan does not reproduce.
	if _, ok := redactCredentials(pattern, false); !ok {
		return ptMarkerOutcome{}, false
	}
	out := make(pyObj, len(data), len(data)+1)
	copy(out, data)
	resolved := false
	for i := range out {
		if out[i].k == "resolved" {
			out[i].v = int64(1) // data["resolved"] = 1 keeps the key's place
			resolved = true
		}
	}
	if !resolved {
		out = append(out, pyKV{"resolved", int64(1)})
	}
	return ptMarkerOutcome{action: ptMarkerResolve, pattern: pattern, newValue: pyDumps(out, true, false)}, true
}

// resolveMarkers runs the planned markers in Python's order.
func (j *ptInvalidateJob) resolveMarkers(r *ptRun, s *ptStore, db *pyDB) {
	for _, m := range j.markers {
		v, _, err := s.getMeta(m.key)
		if err != nil {
			continue // the whole resolve is inside try/except
		}
		out, ok := ptPlanMarker(v, func() (string, bool) { return ptStructureLanguage(j.filePath) })
		if !ok {
			continue // changed since the plan; nothing is written
		}
		switch out.action {
		case ptMarkerClear:
			ptSetMeta(db, m.key, "")
		case ptMarkerResolve:
			ptLogCompressionEvent(r.snap, ptCompressionEvent{
				feature: ptFirstReadEditFollowup, sessionID: j.sid, commandPattern: out.pattern,
				tier: m.tier, verified: m.tier == "measured", qualityPreserved: false, detail: m.detail,
			})
			ptSetMeta(db, m.key, out.newValue)
		}
	}
}

// ptSetMeta is SessionStore.set_meta: INSERT OR REPLACE (a new rowid) + commit.
func ptSetMeta(db *pyDB, key, value string) {
	if _, err := db.exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", key, value); err != nil {
		_ = db.rollback()
		return
	}
	_ = db.commit()
}
