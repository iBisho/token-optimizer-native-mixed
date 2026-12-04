package main

// prr_gone.go: the Read of a file that no longer exists (read_cache.py
// _handle_read_impl, the two os.stat failures):
//
//   - no ledger entry: exit_reason "first_read", the hook returns with nothing
//     written (the Read tool reports the missing file itself);
//   - a ledger entry: the repeated-tool-use check still comes first, then the
//     entry is deleted, exit_reason "file_unavailable", and an allow decision
//     "file_deleted" is logged with the entry's tokens_est.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// prrResolveMissing is Path(raw).resolve() (non-strict) for a path whose tail does
// not exist: the longest existing prefix is resolved, the missing rest is kept as
// typed. Only plain tails are followed (letters, digits, "_-." and no reserved
// device name); anything else hands off as "path".
func prrResolveMissing(raw string) (string, bool) {
	if raw == "" || pyStrip(raw) != raw || !ptQASCII(raw) || !isAbsClean(raw) || strings.HasPrefix(raw, `\\`) {
		return "", false
	}
	tail := ""
	cur := raw
	for {
		if _, err := os.Lstat(cur); err == nil {
			real, ok := ptResolveExisting(cur)
			if !ok {
				return "", false
			}
			if tail != "" {
				real = filepath.Join(real, tail)
			}
			return real, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		name := filepath.Base(cur)
		if !prrPlainName(name) {
			return "", false
		}
		tail = filepath.Join(name, tail)
		cur = parent
	}
}

func prrPlainName(n string) bool {
	if n == "" || strings.HasSuffix(n, ".") {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	base := strings.ToUpper(n)
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9' {
		return false
	}
	return true
}

const (
	prrOpMissing  prrOp = 100 + iota // no entry, no file: nothing is written
	prrOpVanished                    // an entry whose file is gone: the entry is deleted
)

// prrPlanGone plans a Read whose os.Stat failed with err.
func prrPlanGone(job *prrJob, view *prrView, mode, language string, saveCtx bool, filePath string, offset, limit int64, toolUseID string, err error) *prrJob {
	// Only "does not exist" is followed: a permission or path-length failure is
	// the same OSError in Python, but Windows reports these differently.
	if !errors.Is(err, fs.ErrNotExist) {
		return prrNo("stat")
	}
	if view.entry == nil {
		job.fun.state = prrBoolp(false)
		job.exitName = "first_read"
		job.op = prrOpMissing
		return job
	}
	e, ok := prrEntryFromRow(view.entry)
	if !ok {
		return prrNo("entry_shape")
	}
	job.fun.state = prrBoolp(true)
	if toolUseID != "" && e.lastToolUseID == toolUseID {
		job.op = prrOpDuplicate
		job.exitName = "duplicate_tool_use"
		job.decName, job.decReason = "allow", "same_tool_use_id"
		job.decision = prrDecisionExtra(mode, language, false, "same_tool_use_id", offset, limit, nil, e.tokensEst, 0, 0, nil, 0, saveCtx, nil)
		return job
	}
	job.op = prrOpVanished
	job.exitName = "file_unavailable"
	job.decName, job.decReason = "allow", "file_deleted"
	job.decision = prrDecisionExtra(mode, language, false, "file_deleted", offset, limit, nil, e.tokensEst, 0, 0, nil, 0, saveCtx, nil)
	return job
}

// prrDeleteEntry is SessionStore.delete_file_entry; false when the DELETE or the
// commit failed (Python lets that exception end the call before the decision line).
func prrDeleteEntry(db *pyDB, path string) bool {
	if _, err := db.exec("DELETE FROM file_reads WHERE file_path = ?", path); err != nil {
		_ = db.rollback()
		return false
	}
	if err := db.commit(); err != nil {
		_ = db.rollback()
		return false
	}
	return true
}
