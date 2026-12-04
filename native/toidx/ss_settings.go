package main

// ss_settings.go: the settings.json read/write primitives the SessionStart
// blocks share (lifecycle.py):
//
//	_read_settings_json_checked (2476)   ssReadSettingsChecked
//	_read_settings_for_write    (2508)   ssSettingsReadForWrite (records the snapshot)
//	_settings_write_guard       (952)    ssSettingsWriteGuard
//	_write_settings_atomic_locked (1125) ssWriteSettingsLocked
//	_merge_concurrent_settings  (1226)   ssMergeConcurrentSettings
//	_write_settings_atomic      (1282)   ssWriteSettingsAtomic
//	_settings_file_identity, _existing_line_ending, _log_settings_lease_denied,
//	_report_settings_write_refusal
//
// Every caller in this port passes allow_removing_keys=None, so the licensed
// removal paths (an empty allowed set) are the only ones reproduced.
// _SETTINGS_WRITE_READ_STATE is thread-local in Python; a hook process runs
// one SessionStart, so it is package state here.
//
// ssPyEqual is Python's == for decoded JSON values.

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---- Python equality -----------------------------------------------------------

// ssPyNum is a JSON number (or bool) as Python compares it.
func ssPyNum(v any) (isInt bool, i *big.Int, f float64, ok bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return true, big.NewInt(1), 0, true
		}
		return true, big.NewInt(0), 0, true
	case json.Number:
		if pyNumberIsInt(x) {
			z, good := new(big.Int).SetString(string(x), 10)
			if !good {
				ptQFail("json_int_unparsed")
			}
			return true, z, 0, true
		}
		return false, nil, pyFloatOf(x), true
	case float64:
		return false, nil, x, true
	}
	return false, nil, 0, false
}

// ssPyEqual is a == b for values pyJSONLoads produces (dict order ignored,
// 1 == 1.0 == True). A NaN compared by value hands off (Python's identity
// shortcut inside containers decides there).
func ssPyEqual(a, b any) bool {
	ai, aI, aF, aNum := ssPyNum(a)
	bi, bI, bF, bNum := ssPyNum(b)
	if aNum || bNum {
		if !aNum || !bNum {
			return false
		}
		if (!ai && math.IsNaN(aF)) || (!bi && math.IsNaN(bF)) {
			ptQFail("nan_equality")
		}
		switch {
		case ai && bi:
			return aI.Cmp(bI) == 0
		case !ai && !bi:
			return aF == bF
		case ai:
			return ssIntEqFloat(aI, bF)
		default:
			return ssIntEqFloat(bI, aF)
		}
	}
	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)
		return ok && x == y
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !ssPyEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case pyObj:
		y, ok := b.(pyObj)
		if !ok || len(x) != len(y) {
			return false
		}
		for _, kv := range x {
			v, ok := pyObjGet(y, kv.k)
			if !ok || !ssPyEqual(kv.v, v) {
				return false
			}
		}
		return true
	}
	ptQFail("equality_of_unexpected_type")
	return false
}

func ssIntEqFloat(i *big.Int, f float64) bool {
	if math.IsInf(f, 0) || f != math.Trunc(f) {
		return false
	}
	bf := new(big.Float).SetInt(i)
	return bf.Cmp(big.NewFloat(f)) == 0
}

// ssObjCopy is dict(o): a shallow copy (pyObjSet changes its argument).
func ssObjCopy(o pyObj) pyObj {
	return append(pyObj{}, o...)
}

func ssObjHas(o pyObj, k string) bool {
	_, ok := pyObjGet(o, k)
	return ok
}

// ssObjDel is d.pop(k, None) on a copy.
func ssObjDel(o pyObj, k string) pyObj {
	out := pyObj{}
	for _, kv := range o {
		if kv.k != k {
			out = append(out, kv)
		}
	}
	return out
}

// ---- paths ----------------------------------------------------------------------

// ssSettingsPath is measure.SETTINGS_PATH (CLAUDE_DIR/settings.json).
func ssSettingsPath(c *ssCtx) string {
	return filepath.Join(c.env.claudeDir, "settings.json")
}

// ssResolveLoose is str(Path(p).resolve(strict=False)) for an existing path
// or a missing leaf under an existing directory.
func ssResolveLoose(p string) string {
	if ptQExists(p) {
		r, ok := ptResolveExisting(p)
		if !ok {
			ptQFail("path_resolve")
		}
		return r
	}
	dir, ok := ptResolveExisting(filepath.Dir(p))
	if !ok {
		ptQFail("path_resolve_missing_parent")
	}
	return filepath.Join(dir, filepath.Base(p))
}

// ssIsRegular is _is_regular_file (stat follows symlinks).
func ssIsRegular(p string) bool { return isFileFollow(p) }

// ---- reads ----------------------------------------------------------------------

// ssReadSettingsChecked is _read_settings_json_checked: (data, ok). A missing
// file is ({}, true); anything unreadable or malformed is ({}, false).
func ssReadSettingsChecked(c *ssCtx) (any, bool) {
	f := ptQReadJSON(ssSettingsPath(c), true)
	switch f.state {
	case ptQFileMissing:
		return pyObj{}, true
	case ptQFileOK:
		return f.v, true
	}
	return pyObj{}, false
}

// ssSettingsState is lifecycle's _SETTINGS_WRITE_READ_STATE.
type ssSettingsSnapshot struct {
	path string
	base pyObj
}

var ssSettingsState struct {
	snapshot        *ssSettingsSnapshot
	lastRefusal     string
	identityChanged bool
	osError         bool
}

// ssSettingsReadForWrite is _read_settings_for_write() (allow_missing=False):
// the dict and true, recording the (resolved path, copy) snapshot the write
// merges against; ({}, false) for a missing, unreadable or non-dict file.
func ssSettingsReadForWrite(c *ssCtx) (pyObj, bool) {
	data, ok := ssReadSettingsChecked(c)
	if !ok {
		return pyObj{}, false
	}
	d, isObj := data.(pyObj)
	if !isObj {
		return pyObj{}, false
	}
	p := ssSettingsPath(c)
	if !ptQExists(p) {
		return pyObj{}, false
	}
	ssSettingsState.snapshot = &ssSettingsSnapshot{path: ssResolveLoose(p), base: ssObjCopy(d)}
	return d, true
}

// ---- identity, line ending, refusals ---------------------------------------------

type ssFileIdentity struct {
	present bool
	fi      os.FileInfo
}

// ssSettingsFileIdentity is _settings_file_identity(path).
func ssSettingsFileIdentity(p string) ssFileIdentity {
	st, err := os.Stat(p)
	if err != nil {
		return ssFileIdentity{}
	}
	return ssFileIdentity{present: true, fi: st}
}

func (a ssFileIdentity) equal(b ssFileIdentity) bool {
	if !a.present || !b.present {
		return a.present == b.present
	}
	return a.fi.ModTime().UnixNano() == b.fi.ModTime().UnixNano() && a.fi.Size() == b.fi.Size() && os.SameFile(a.fi, b.fi)
}

// ssExistingLineEnding is _existing_line_ending.
func ssExistingLineEnding(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return "\n"
	}
	defer f.Close()
	buf := make([]byte, 1_048_576)
	n, _ := io.ReadFull(f, buf)
	raw := string(buf[:n])
	crlf := strings.Count(raw, "\r\n")
	if crlf > strings.Count(raw, "\n")-crlf {
		return "\r\n"
	}
	return "\n"
}

const ssSettingsChangedRefusal = "settings.json changed while Token Optimizer was writing it (another " +
	"program saved it twice in a row); nothing was written, your latest edit is kept"

// ssReportSettingsRefusal is _report_settings_write_refusal (stderr).
func ssReportSettingsRefusal(c *ssCtx, why string) {
	c.Warn("  [Token Optimizer] REFUSED settings.json write: " + why + ".\n" +
		"  Nothing was written; your settings.json is untouched. This guard " +
		"exists because a write like this silently erased user settings. " +
		"If the removal was intended, the caller must declare it " +
		"via allow_removing_keys.\n")
}

// ssLogSettingsLeaseDenied is _log_settings_lease_denied: one line in
// DAEMON_LOG_DIR/settings-lease-denials.log (text mode, capped at 1 MiB).
func ssLogSettingsLeaseDenied(c *ssCtx) {
	ssSettingsState.lastRefusal = "lease denied (another writer holds the settings lock)"
	dir := filepath.Join(c.snap, "logs")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return
	}
	p := filepath.Join(dir, "settings-lease-denials.log")
	ssCapAppendLog(p, 1<<20)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	if err != nil {
		return
	}
	_, _ = f.WriteString(time.Now().Format("2006-01-02T15:04:05") + " lease denied\r\n")
	_ = f.Close()
}

// ssCapAppendLog is cache_policy._cap_append_log: past maxBytes keep the
// newest half from its first full line, truncated in place.
func ssCapAppendLog(p string, maxBytes int64) {
	st, err := os.Stat(p)
	if err != nil || st.Size() <= maxBytes {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	tail := raw
	if half := int(maxBytes / 2); len(raw) > half {
		tail = raw[len(raw)-half:]
	}
	if nl := strings.IndexByte(string(tail), '\n'); nl >= 0 && nl < len(tail)-1 {
		tail = tail[nl+1:]
	}
	_ = os.WriteFile(p, tail, 0o666)
}

// ---- the guard and the locked write -------------------------------------------------

// ssSettingsWriteGuard is _settings_write_guard(data, None, dest).
func ssSettingsWriteGuard(data pyObj, dest string) (bool, string) {
	if _, err := os.Lstat(dest); err == nil && !ssIsRegular(dest) {
		return false, "settings.json on disk is not a regular file; cannot prove this write is non-destructive"
	}
	f := ptQReadJSON(dest, true)
	switch f.state {
	case ptQFileMissing:
		return true, "no settings.json on disk; nothing to preserve"
	case ptQFileBadUTF8, ptQFileBadJSON:
		return false, "settings.json on disk is malformed; cannot prove this write is non-destructive"
	case ptQFileReadError, ptQFileNotRegular:
		return false, "settings.json on disk is unreadable (PermissionError); cannot prove this write is non-destructive"
	}
	if st, err := os.Stat(dest); err == nil && st.Mode().Perm()&0o222 == 0 {
		return false, "settings.json has no write bits set -- it was made " +
			"read-only on purpose; refusing to replace a file " +
			"the user froze"
	}
	cur, ok := f.v.(pyObj)
	if !ok {
		return false, "settings.json on disk is not a JSON object; refusing to overwrite"
	}
	var dropped []string
	for _, kv := range cur {
		if !ssObjHas(data, kv.k) {
			dropped = append(dropped, kv.k)
		}
	}
	if len(dropped) > 0 {
		sort.Strings(dropped)
		return false, "would DROP top-level key(s): " + strings.Join(ssUniq(dropped), ", ")
	}
	curEnv, ok1 := ptQGet(cur, "env", nil).(pyObj)
	outEnv, ok2 := ptQGet(data, "env", nil).(pyObj)
	if ok1 && ok2 {
		var nested []string
		for _, kv := range curEnv {
			if !ssObjHas(outEnv, kv.k) {
				nested = append(nested, "env."+kv.k)
			}
		}
		if len(nested) > 0 {
			sort.Strings(nested)
			return false, "would DROP env var(s): " + strings.Join(ssUniq(nested), ", ")
		}
	}
	return true, "ok"
}

func ssUniq(sorted []string) []string {
	var out []string
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// ssWriteSettingsLocked is _write_settings_atomic_locked(data, None, report,
// expect): the settings lease must be held.
func ssWriteSettingsLocked(c *ssCtx, data pyObj, report bool, expect *ssFileIdentity) bool {
	ssSettingsState.identityChanged = false
	ssSettingsState.osError = false
	dest := ssResolveLoose(ssSettingsPath(c))
	if ok, why := ssSettingsWriteGuard(data, dest); !ok {
		ssSettingsState.lastRefusal = why
		if report {
			ssReportSettingsRefusal(c, why)
		}
		return false
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".settings-*.json")
	if err != nil {
		ssNoteSettingsOSError(err)
		return false
	}
	name := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = os.Remove(name)
		}
	}()
	eol := ssExistingLineEnding(dest)
	_, werr := tmp.WriteString(strings.ReplaceAll(pyDumpsIndent(data, false), "\n", eol) + eol)
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		if werr == nil {
			werr = cerr
		}
		ssNoteSettingsOSError(werr)
		return false
	}
	if expect != nil && !ssSettingsFileIdentity(dest).equal(*expect) {
		ssSettingsState.identityChanged = true
		return false
	}
	if err := os.Rename(name, dest); err != nil {
		ssNoteSettingsOSError(err)
		return false
	}
	done = true
	return true
}

func ssNoteSettingsOSError(err error) {
	hint := ""
	if errors.Is(err, fs.ErrPermission) {
		hint = "; another program may have it open"
	}
	ssSettingsState.lastRefusal = "could not write settings.json (" + err.Error() + ")" + hint
	ssSettingsState.osError = true
}

// ssMergeConcurrentSettings is _merge_concurrent_settings(snapshot, mine, None).
func ssMergeConcurrentSettings(c *ssCtx, snap *ssSettingsSnapshot, mine pyObj) pyObj {
	if snap == nil {
		return nil
	}
	if snap.path != ssResolveLoose(ssSettingsPath(c)) {
		return nil
	}
	base := snap.base
	for _, kv := range base {
		if !ssObjHas(mine, kv.k) {
			return nil
		}
	}
	freshV, ok := ssReadSettingsChecked(c)
	fresh, isObj := freshV.(pyObj)
	if !ok || !isObj || !ptQExists(ssSettingsPath(c)) {
		return nil
	}
	if ssPyEqual(fresh, base) {
		return nil
	}
	merged := ssObjCopy(fresh)
	for _, kv := range mine {
		if bv, in := pyObjGet(base, kv.k); in && ssPyEqual(bv, kv.v) {
			continue
		}
		baseEnv, ok1 := ptQGet(base, "env", nil).(pyObj)
		freshEnv, ok2 := ptQGet(fresh, "env", nil).(pyObj)
		val, ok3 := kv.v.(pyObj)
		if kv.k == "env" && ok3 && ok1 && ok2 {
			env := ssObjCopy(freshEnv)
			for _, ev := range val {
				if bv, in := pyObjGet(baseEnv, ev.k); !in || !ssPyEqual(bv, ev.v) {
					env = pyObjSet(env, ev.k, ev.v)
				}
			}
			merged = pyObjSet(merged, "env", env)
		} else {
			merged = pyObjSet(merged, kv.k, kv.v)
		}
	}
	return merged
}

// ssWriteSettingsAtomic is _write_settings_atomic(data) (no licensed removals,
// not user-initiated): the 75 ms cohort-throttled lease, two merge tries
// against concurrent saves, then the refusal / re-merge tail.
func ssWriteSettingsAtomic(c *ssCtx, data pyObj) bool {
	snap := ssSettingsState.snapshot
	ssSettingsState.snapshot = nil
	ssSettingsState.lastRefusal = ""
	settings := ssSettingsPath(c)
	l := newPtLease(filepath.Join(filepath.Dir(settings), ".settings.lease"), 0.075, true)
	if c.dl != nil {
		l.deadline = ptLeaseDeadline(c.dl.remaining)
	}
	if !l.acquire() {
		ssLogSettingsLeaseDenied(c)
		return false
	}
	defer l.release()
	exhausted := true
	for attempt := 0; attempt < 2; attempt++ {
		var identity *ssFileIdentity
		if snap != nil {
			id := ssSettingsFileIdentity(settings)
			identity = &id
		}
		payload := ssMergeConcurrentSettings(c, snap, data)
		if payload == nil {
			payload = data
		}
		if ssWriteSettingsLocked(c, payload, false, identity) {
			return true
		}
		if !ssSettingsState.identityChanged {
			exhausted = false
			break
		}
	}
	if exhausted {
		ssSettingsState.lastRefusal = ssSettingsChangedRefusal
		ssReportSettingsRefusal(c, ssSettingsChangedRefusal)
		return false
	}
	if ssSettingsState.osError {
		return false
	}
	refusal := ssSettingsState.lastRefusal
	refuse := func() bool {
		if refusal != "" {
			ssReportSettingsRefusal(c, refusal)
		}
		return false
	}
	if snap == nil {
		return refuse()
	}
	if snap.path != ssResolveLoose(settings) {
		return refuse()
	}
	for _, kv := range snap.base {
		if !ssObjHas(data, kv.k) {
			return refuse()
		}
	}
	identity := ssSettingsFileIdentity(settings)
	fresh, ok := ssSettingsReadForWrite(c)
	if !ok {
		return refuse()
	}
	merged := ssObjCopy(fresh)
	for _, kv := range data {
		if bv, in := pyObjGet(snap.base, kv.k); in && ssPyEqual(bv, kv.v) {
			continue
		}
		merged = pyObjSet(merged, kv.k, kv.v)
	}
	if ssWriteSettingsLocked(c, merged, false, &identity) {
		return true
	}
	if ssSettingsState.identityChanged {
		ssSettingsState.lastRefusal = ssSettingsChangedRefusal
		ssReportSettingsRefusal(c, ssSettingsChangedRefusal)
	}
	return false
}
