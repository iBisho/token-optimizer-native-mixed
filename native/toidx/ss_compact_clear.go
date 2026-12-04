package main

// ss_compact_clear.go: _sub_clear_compacted (SessionStart compact / clear):
//
//	measure._clear_resume_dedup_markers(session_id)      ssClearResumeDedup
//	read_cache.handle_clear_compacted(payload, quiet)     ssClearPlan.run
//	  SessionStore(sid, busy_timeout_ms).reset_context_state()
//	  session_store.mark_context_reset(sid)              ssMarkContextReset
//	    _measure.context_reset_marker.publish            ssPublishReset
//	    hook_provenance._exclusive                       ssResetLock (ss_compact_lock_*.go)
//
// Everything the port cannot reproduce is decided before the first write
// (ssPlanClear): a stale temp file publish's _clean would judge with
// owner_is_gone, a marker whose float() this port cannot judge, a session id
// SessionStore would swap for a random fallback store.

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	ssClearNoInput = "[read_cache] --clear-compacted FAILED: no stdin hook input; live session file_reads left intact (not cleared)\n"
	ssClearNoSID   = "[read_cache] --clear-compacted FAILED: no session_id in hook input; live session file_reads left intact (not cleared)\n"
)

func ssClearCompactedStep(c *ssCtx) {
	nonEmpty := len(c.in) > 0
	var plan *ssClearPlan
	if nonEmpty {
		plan = ssPlanClear(c)
		ssClearResumeDedup(c.env, c.in["session_id"])
	}
	if c.budget(10, -1) < 0.1 {
		return
	}
	if !nonEmpty {
		c.Warn(ssClearNoInput)
		return
	}
	plan.run(c)
}

// ---- resume dedup markers -------------------------------------------------------------------

// ssClearResumeDedup is _clear_resume_dedup_markers(session_id): unlink every
// QUALITY_CACHE_DIR/once-resume-<16 hex>-<safe sid>.json.
func ssClearResumeDedup(e *ptQEnv, v any) {
	sid := ssSIDArg(v)
	if sid == "" {
		return
	}
	safe := ptSanitizeSessionID(sid)
	if safe == "unknown" {
		return
	}
	entries, err := os.ReadDir(e.cacheDir)
	if err != nil {
		return
	}
	for _, en := range entries {
		if !ssDedupMarkerName(en.Name(), safe) {
			continue
		}
		if en.Type()&fs.ModeSymlink != 0 {
			ptQFail("resume dedup marker that is a link")
		}
		if en.IsDir() {
			continue // unlink() of a directory fails, ignored
		}
		_ = os.Remove(filepath.Join(e.cacheDir, en.Name()))
	}
}

// ssDedupMarkerName is pattern.fullmatch(name) for
// once-resume-[0-9a-f]{16}-<re.escape(safe)>\.json.
func ssDedupMarkerName(name, safe string) bool {
	const prefix = "once-resume-"
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, "-"+safe+".json") {
		return false
	}
	mid := name[len(prefix) : len(name)-len("-"+safe+".json")]
	if len(mid) != 16 {
		return false
	}
	for i := 0; i < len(mid); i++ {
		if !(mid[i] >= '0' && mid[i] <= '9' || mid[i] >= 'a' && mid[i] <= 'f') {
			return false
		}
	}
	return true
}

// ---- handle_clear_compacted -------------------------------------------------------------------

type ssClearPlan struct {
	noSID  bool
	sid    string
	busyMS int
	marker bool // mark_context_reset runs (no agent_id)
}

// ssPlanClear decides handle_clear_compacted(hook_input, quiet=True) read-only.
func ssPlanClear(c *ssCtx) *ssClearPlan {
	var raw any = "unknown"
	agent := pyTruthy(c.in["agent_id"])
	switch {
	case agent:
		raw = c.in["agent_id"]
	case pyTruthy(c.in["session_id"]):
		raw = c.in["session_id"]
	}
	sid, isStr := raw.(string)
	if !isStr {
		ptQFail("agent_id or session_id of an unusual type")
	}
	if sid == "" || sid == "unknown" {
		return &ssClearPlan{noSID: true}
	}
	busyRaw, set := c.env.env("TOKEN_OPTIMIZER_CLEAR_COMPACTED_BUSY_TIMEOUT")
	if !set {
		busyRaw = "5000"
	}
	busy, valid, sure := pyIntStr(busyRaw)
	if !sure {
		ptQFail("busy timeout int() this port cannot judge")
	}
	if !valid {
		busy = 5000
	}
	busy = max(0, busy)
	if busy > math.MaxInt32 {
		ptQFail("busy timeout beyond SQLite's int")
	}
	if !ptSessionIDOK(sid) {
		ptQFail("session id SessionStore would replace with a random fallback store")
	}
	p := &ssClearPlan{sid: sid, busyMS: int(busy), marker: !agent}
	if p.marker {
		ssPlanPublish(filepath.Join(c.snap, "tool-archive", sid))
	}
	return p
}

// ssPlanPublish refuses the publish shapes the port does not reproduce: a
// stale .context-reset-<pid>-<hex>.tmp _clean would remove only when its
// owner is gone, and a marker whose float() this port cannot judge.
func ssPlanPublish(dir string) {
	if entries, err := os.ReadDir(dir); err == nil {
		cutoff := time.Now().Add(-86400 * time.Second)
		for _, en := range entries {
			name := en.Name()
			if !strings.HasPrefix(name, ".context-reset-") || !strings.HasSuffix(name, ".tmp") || len(name) < len(".context-reset-")+len(".tmp") {
				continue
			}
			parts := strings.Split(name[len(".context-reset-"):len(name)-len(".tmp")], "-")
			if len(parts) != 2 || len(parts[1]) != 32 || parts[0] == "" {
				continue
			}
			if !ptQASCII(parts[0]) {
				ptQFail("context-reset temp name with a non-ASCII pid")
			}
			if ok, _ := ptASCIIDigits(parts[0]); !ok || strings.Trim(parts[1], "0123456789abcdef") != "" {
				continue
			}
			info, err := en.Info()
			if err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
				ptQFail("stale context-reset temp file (owner_is_gone)")
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "context_reset_at")); err == nil && utf8.Valid(data) {
		if _, _, sure := pyParseFloatStr(ssMarkerText(data)); !sure {
			ptQFail("context reset marker float() this port cannot judge")
		}
	}
}

// ssMarkerText is marker.read_text(encoding="utf-8").strip().
func ssMarkerText(data []byte) string {
	return pyStrip(strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n"))
}

// run is handle_clear_compacted after the plan.
func (p *ssClearPlan) run(c *ssCtx) {
	if p.noSID {
		c.Warn(ssClearNoSID)
		return
	}
	s := newPtStore(c.snap, p.sid)
	s.busyMS = p.busyMS
	err := ssResetContextState(s)
	s.close()
	if err != nil {
		if isOperational(err) {
			c.Warn("[read_cache] --clear-compacted FAILED: " + ssExcText(err) + "; file_reads for " + p.sid +
				" left intact (not cleared)\n")
		} else {
			c.Warn("Traceback (most recent call last):\n" + err.Error() + "\n") // an uncaught exception: the runner logs it
		}
		return
	}
	if p.marker {
		ssMarkContextReset(c, p.sid)
	}
}

// ssExcText is str(exc) of a sqlite3 error.
func ssExcText(err error) string {
	var pe *pyDBError
	if errors.As(err, &pe) {
		return pe.msg
	}
	return err.Error()
}

// ssResetContextState is SessionStore.reset_context_state(): one transaction.
func ssResetContextState(s *ptStore) error {
	db, err := s.connect()
	if err != nil {
		return err
	}
	for _, st := range []string{
		"DELETE FROM file_reads",
		"DELETE FROM cached_content",
		"DELETE FROM command_outputs",
		"DELETE FROM command_run_streaks",
		"DELETE FROM hint_serves",
		"DELETE FROM session_meta WHERE key GLOB 'shadow_fr:*' OR key GLOB 'active_fr:*'",
		"INSERT INTO session_meta (key, value) VALUES ('reset_epoch', '1') " +
			"ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)",
	} {
		if _, err := db.exec(st); err != nil {
			_ = db.rollback()
			return err
		}
	}
	if err := db.commit(); err != nil {
		_ = db.rollback()
		return err
	}
	return nil
}

// ---- mark_context_reset ------------------------------------------------------------------------

// ssMarkContextReset is session_store.mark_context_reset(sid) for an id that
// passed ptSessionIDOK (so _context_reset_marker always names a file).
func ssMarkContextReset(c *ssCtx, sid string) {
	marker := filepath.Join(c.snap, "tool-archive", sid, "context_reset_at")
	held, err := ssPublishReset(marker, ptQEpoch(time.Now()))
	switch {
	case err != nil:
		c.Warn("[Session Store] Context reset marker not updated: " + err.Error() + "\n")
	case !held:
		c.Warn("[Session Store] Context reset marker not updated: lock busy\n")
	}
}

// ssPublishReset is context_reset_marker.publish(marker, now): false when the
// stripe lock stayed busy for 2 s, an error where Python raises OSError.
func ssPublishReset(marker string, now float64) (bool, error) {
	dir := filepath.Dir(marker)
	if err := pyMkdir(dir, 0o700); err != nil {
		return false, err
	}
	root := filepath.Join(filepath.Dir(filepath.Dir(dir)), "session-store")
	if err := pyMkdir(root, 0o700); err != nil {
		return false, err
	}
	sum := sha256.Sum256([]byte(marker))
	release, held := ssResetLock(filepath.Join(root, fmt.Sprintf(".context-reset-guard-%x", sum[0]&15)), 2*time.Second)
	if !held {
		return false, nil
	}
	defer release()
	// _clean(marker.parent): the plan handed off any file it would remove.
	if data, err := os.ReadFile(marker); err == nil && utf8.Valid(data) {
		if f, valid, sure := pyParseFloatStr(ssMarkerText(data)); sure && valid && !math.IsNaN(f) && !math.IsInf(f, 0) {
			now = max(now, f)
		}
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".context-reset-%d-%s.tmp", os.Getpid(), ptQRandHex(16)))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	_, werr := f.WriteString(pyRepr(now))
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, marker)
	}
	if rerr := os.Remove(tmp); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) && werr == nil {
		werr = rerr
	}
	if werr != nil {
		return false, werr
	}
	return true, nil
}
