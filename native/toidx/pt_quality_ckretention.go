package main

// pt_quality_ckretention.go: what compact_capture does around its files:
// _write_checkpoint_atomic, list_checkpoints / _safe_checkpoint_file,
// _checkpoints_to_prune + checkpoint_retention.exclude_latest,
// _cleanup_checkpoints, _cleanup_quality_cache, _rotate_checkpoint_events and
// _append_checkpoint_event (slice B4f of posttool-spec.md section 13).
//
// Python writes these files in text mode, which on Windows turns every "\n"
// into "\r\n": ptQCRLF does the same.

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ptQCheckpointNameRe = mustPy(`^(?P<sid>.+)-\d{8}-\d{6}(?:-(?P<trigger>[^.]+))?\.md$`, 0)
	ptQCheckpointTrigRe = mustPy(`-\d{8}-\d{6}-(?:u[0-9a-f]{16}(?:-(.+))?|(.+))\.md$`, 0)
)

// ptQCRLF is the text-mode newline translation of a Windows write.
func ptQCRLF(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }

func (e *ptQEnv) checkpointDir() string { return filepath.Join(e.cacheDir, "checkpoints") }
func (e *ptQEnv) checkpointEventLog() string {
	return filepath.Join(e.cacheDir, "checkpoint-events.jsonl")
}

// ptQRandHex is os.urandom(n).hex().
func ptQRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ptQWriteCheckpointAtomic is _write_checkpoint_atomic(path, content).
func (e *ptQEnv) writeCheckpointAtomic(path, content string) bool {
	dir := e.checkpointDir()
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".checkpoint-*.md")
	if err != nil {
		return false
	}
	tmp := f.Name()
	_, werr := f.WriteString(ptQCRLF(content))
	if cerr := f.Close(); werr != nil || cerr != nil {
		_ = os.Remove(tmp)
		return false
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}

// ---- listing and retention ---------------------------------------------------------------

type ptQCheckpoint struct {
	path     string
	filename string
	created  time.Time // naive local wall time, as a UTC-zoned value
	trigger  string
	mtime    time.Time // the file's modification time (created.timestamp() is its epoch)
}

// ptQLocalNaive is datetime.fromtimestamp(t) (naive local time) as a UTC value
// that compares like the naive datetime. The C runtime's zone is only
// reproduced when TZ is unset.
func (e *ptQEnv) localNaive(t time.Time) time.Time {
	if _, set := e.env("TZ"); set {
		ptQFail("TZ changes the C runtime's local time")
	}
	l := t.In(time.Local)
	us := (l.Nanosecond() + 500) / 1000
	return time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), l.Second(), us*1000, time.UTC)
}

// safeCheckpointFile is _safe_checkpoint_file: the file's path, or "" for
// None (a symlink, not a file).
func (e *ptQEnv) safeCheckpointFile(path string) string {
	li, err := os.Lstat(path)
	if err != nil || li.Mode()&os.ModeSymlink != 0 {
		return ""
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	return path
}

// listCheckpoints is list_checkpoints() (no age limit), newest first.
func (e *ptQEnv) listCheckpoints() []ptQCheckpoint {
	dir := e.checkpointDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, en := range entries {
		names = append(names, en.Name())
	}
	sort.Slice(names, func(i, j int) bool { return strings.ToLower(names[i]) < strings.ToLower(names[j]) })
	var out []ptQCheckpoint
	for _, name := range names {
		if !strings.HasSuffix(strings.ToLower(name), ".md") || len(name) < 3 || strings.HasPrefix(name, ".checkpoint-") {
			continue
		}
		path := e.safeCheckpointFile(filepath.Join(dir, name))
		if path == "" {
			continue
		}
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		trigger := "auto"
		if m := pySearch(ptQCheckpointTrigRe, name); m != nil {
			if g, ok := ptQGroup(m, 1); ok && g != "" {
				trigger = g
			} else if g, ok := ptQGroup(m, 2); ok && g != "" {
				trigger = g
			}
		}
		out = append(out, ptQCheckpoint{path, name, e.localNaive(st.ModTime()), trigger, st.ModTime()})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].created.After(out[j].created) })
	return out
}

// checkpointSession is _checkpoint_session(filename).
func ptQCheckpointSession(filename string) string {
	if m := pyMatch(ptQCheckpointNameRe, filename); m != nil {
		if g, ok := ptQGroup(m, 1); ok {
			return g
		}
	}
	return filename
}

// checkpointsToPrune is _checkpoints_to_prune(checkpoints) with the defaults.
func (e *ptQEnv) checkpointsToPrune(cps []ptQCheckpoint) []ptQCheckpoint {
	now := e.localNaive(e.now)
	days := e.intEnv("TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_DAYS", 7)
	totalMax := max(1, e.intEnv("TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_MAX", 400))
	perSession := max(1, e.intEnv("TOKEN_OPTIMIZER_CHECKPOINT_PER_SESSION", 5))
	if days > 700000 || days < -700000 {
		ptQFail("retention window beyond timedelta")
	}
	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)

	var prune, newest, extra []ptQCheckpoint
	for _, cp := range cps {
		if cp.created.Before(cutoff) {
			prune = append(prune, cp)
		}
	}
	type kept struct {
		count    int64
		triggers map[string]bool
	}
	seen := map[string]*kept{}
	for _, cp := range cps {
		if cp.created.Before(cutoff) {
			continue
		}
		sid := ptQCheckpointSession(cp.filename)
		k := seen[sid]
		if k == nil {
			k = &kept{triggers: map[string]bool{}}
			seen[sid] = k
		}
		trigger := cp.trigger
		if trigger == "" {
			trigger = "auto"
		}
		switch {
		case k.count == 0:
			newest = append(newest, cp)
		case k.count < perSession || !k.triggers[trigger]:
			extra = append(extra, cp)
		default:
			prune = append(prune, cp)
			continue
		}
		k.count++
		k.triggers[trigger] = true
	}
	over := int64(len(newest)+len(extra)) - totalMax
	if over > 0 {
		var dropExtra []ptQCheckpoint
		for i := len(extra) - 1; i >= 0 && int64(len(dropExtra)) < over; i-- {
			dropExtra = append(dropExtra, extra[i])
		}
		prune = append(prune, dropExtra...)
	}
	return prune
}

// checkpointRestorable is _checkpoint_has_restorable_body(path).
func (e *ptQEnv) checkpointRestorable(path string) bool {
	if path == "" {
		return false
	}
	cp := e.safeCheckpointFile(path)
	if cp == "" {
		return false
	}
	content := ""
	if data, err := os.ReadFile(cp); err == nil {
		if !utf8Valid(data) {
			ptQFail("checkpoint file that is not UTF-8 (errors=\"replace\")")
		}
		content = strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	}
	lines := strings.Split(content, "\n")
	var kept []string
	if len(lines) > 2 {
		for _, ln := range lines[2:] {
			if pyStrip(ln) != "" {
				kept = append(kept, ln)
			}
		}
	}
	body := strings.Join(kept, "\n")
	if strings.Contains(body, "## ") && pyStrLen(pyStrip(body)) > 20 {
		return true
	}
	return len(e.readCheckpointSidecar(cp)) > 0
}

// readCheckpointSidecar is _read_checkpoint_sidecar(path).
func (e *ptQEnv) readCheckpointSidecar(path string) pyObj {
	side := strings.TrimSuffix(path, filepath.Ext(path)) + ".json"
	f := ptQReadJSON(side, false)
	if f.state == ptQFileOK {
		if o, ok := f.v.(pyObj); ok {
			return o
		}
	}
	return nil
}

func utf8Valid(b []byte) bool { return utf8.Valid(b) }

// cleanupCheckpoints is _cleanup_checkpoints() (dry: decide only).
func (e *ptQEnv) cleanupCheckpoints(dry bool) {
	if !ptQExists(e.checkpointDir()) {
		return
	}
	cps := e.listCheckpoints()
	if len(cps) == 0 {
		return
	}
	prune := e.checkpointsToPrune(cps)
	if len(prune) == 0 {
		return
	}
	// checkpoint_retention.exclude_latest
	candidates := map[string]bool{}
	for _, cp := range prune {
		candidates[ptQCheckpointSession(cp.filename)] = true
	}
	newest := map[string]ptQCheckpoint{}
	var newestOrder []string
	for _, cp := range cps {
		sid := ptQCheckpointSession(cp.filename)
		if candidates[sid] {
			if _, has := newest[sid]; !has {
				newest[sid] = cp
				newestOrder = append(newestOrder, sid)
			}
		}
	}
	keep := map[string]bool{}
	missing := map[string]bool{}
	for _, sid := range newestOrder {
		cp := newest[sid]
		keep[cp.filename] = true
		if !e.checkpointRestorable(cp.path) {
			missing[sid] = true
		}
	}
	for _, cp := range cps {
		sid := ptQCheckpointSession(cp.filename)
		if missing[sid] && e.checkpointRestorable(cp.path) {
			keep[cp.filename] = true
			delete(missing, sid)
		}
	}
	if dry {
		return
	}
	for _, cp := range prune {
		if keep[cp.filename] {
			continue
		}
		if err := os.Remove(cp.path); err != nil {
			continue
		}
		_ = os.Remove(strings.TrimSuffix(cp.path, filepath.Ext(cp.path)) + ".json")
	}
}

// cleanupQualityCache is _cleanup_quality_cache().
func (e *ptQEnv) cleanupQualityCache(dry bool) {
	days := e.intEnv("TOKEN_OPTIMIZER_QUALITY_CACHE_RETENTION_DAYS", 7)
	if days <= 0 {
		return
	}
	entries, err := os.ReadDir(e.cacheDir)
	if err != nil {
		return
	}
	cutoff := float64(e.now.UnixNano())/1e9 - float64(days*86400)
	for _, en := range entries {
		low := strings.ToLower(en.Name())
		if !strings.HasSuffix(low, ".json") {
			continue
		}
		match := false
		for _, pre := range []string{"quality-cache-", "once-", "resumable-"} {
			if strings.HasPrefix(low, pre) && len(low) >= len(pre)+len(".json") {
				match = true
			}
		}
		if !match || en.IsDir() {
			continue
		}
		path := filepath.Join(e.cacheDir, en.Name())
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		if float64(st.ModTime().UnixNano())/1e9 < cutoff && !dry {
			_ = os.Remove(path)
		}
	}
}

// rotateCheckpointEvents is _rotate_checkpoint_events().
func (e *ptQEnv) rotateCheckpointEvents(dry bool) {
	file := e.checkpointEventLog()
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() {
		return
	}
	data, err := os.ReadFile(file)
	if err != nil || !utf8Valid(data) {
		return // OSError / UnicodeDecodeError: swallowed
	}
	limit := e.intEnv("TOKEN_OPTIMIZER_CHECKPOINT_EVENT_MAX", 1000)
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	lines := pySplitlines(text)
	if int64(len(lines)) <= limit {
		return
	}
	if limit <= 0 {
		// lines[-0:] keeps everything, lines[-(-n):] drops the head.
		ptQFail("non-positive TOKEN_OPTIMIZER_CHECKPOINT_EVENT_MAX")
	}
	if dry {
		return
	}
	keep := lines[int64(len(lines))-limit:]
	f, err := os.CreateTemp(filepath.Dir(file), "tmp*.tmp")
	if err != nil {
		return
	}
	tmp := f.Name()
	_, werr := f.WriteString(ptQCRLF(strings.Join(keep, "\n") + "\n"))
	if cerr := f.Close(); werr != nil || cerr != nil {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, file); err != nil {
		_ = os.Remove(tmp)
	}
}

// appendCheckpointEvent is _append_checkpoint_event(...) (a no-op unless
// TOKEN_OPTIMIZER_CHECKPOINT_TELEMETRY is on).
func (e *ptQEnv) appendCheckpointEvent(dry bool, sessionID, trigger, checkpointPath string, fillPct, qualityScore any,
	placeholder, qualityUnmeasured bool) {
	raw, _ := e.env("TOKEN_OPTIMIZER_CHECKPOINT_TELEMETRY")
	switch strings.ToLower(raw) {
	case "1", "true", "yes", "on":
	default:
		if !ptQASCII(raw) {
			ptQFail("non-ASCII TOKEN_OPTIMIZER_CHECKPOINT_TELEMETRY")
		}
		return
	}
	ts := e.now
	if !dry {
		ts = time.Now()
	}
	event := pyObj{
		{"timestamp", ptQUTCISO(ts)},
		{"platform", "claude-code"},
		{"session_id", ptSanitizeSessionID(sessionID)},
		{"trigger", trigger},
		{"checkpoint_path", checkpointPath},
	}
	if fillPct != nil {
		event = append(event, pyKV{"fill_pct", pyRoundN(ptQMustNum(fillPct), 1).value()})
	}
	if qualityScore != nil {
		event = append(event, pyKV{"quality_score", pyRoundN(ptQMustNum(qualityScore), 1).value()})
	}
	if placeholder {
		event = append(event, pyKV{"placeholder", true})
	}
	if qualityUnmeasured {
		event = append(event, pyKV{"quality_unmeasured", true})
	}
	if dry {
		return
	}
	if err := os.MkdirAll(filepath.Dir(e.checkpointEventLog()), 0o777); err != nil {
		return
	}
	f, err := os.OpenFile(e.checkpointEventLog(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(ptQCRLF(pyDumps(event, true, false) + "\n"))
	_ = f.Close()
}
