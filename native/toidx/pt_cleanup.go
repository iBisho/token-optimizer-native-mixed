package main

// pt_cleanup.go: archive_result.cleanup_old_archives (the retention pass
// _cleanup_archives_if_due runs at most once per interval): expired and
// inactive session archives removed, the current and active sessions only
// pruned, and the aggregate file / byte caps enforced oldest first.

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// ptSnapshotCandidates is plugin_env.snapshot_dir_candidates().
func ptSnapshotCandidates() ([]string, bool) {
	if ov := pyStrip(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")); ov != "" {
		p, ok := ptPathOverride(ov)
		return []string{p}, ok
	}
	active, ok := ptPluginDataDir()
	if !ok {
		return nil, false
	}
	home, ok := ptClaudeHome()
	if !ok {
		return nil, false
	}
	var out []string
	if active != "" {
		out = append(out, filepath.Join(active, "data"))
	}
	base := filepath.Join(home, "plugins", "data")
	if isDirFollow(base) {
		matches, err := filepath.Glob(filepath.Join(base, "token-optimizer-*"))
		if err != nil {
			return nil, false
		}
		sort.Slice(matches, func(i, j int) bool { return filepath.Base(matches[i]) < filepath.Base(matches[j]) })
		for _, m := range matches {
			if !isSafeSubdir(m, base) {
				continue
			}
			if active != "" && samePath(ptResolveLoose(m), ptResolveLoose(active)) {
				continue
			}
			out = append(out, filepath.Join(m, "data"))
		}
	}
	if len(out) == 0 {
		out = append(out, filepath.Join(home, "_backups", "token-optimizer"))
	}
	return out, true
}

// ptResolveLoose is Path.resolve(strict=False) as far as a comparison key
// needs it: the deepest existing ancestor with its links resolved, the
// missing tail appended as written. (Used only to tell roots apart; an 8.3
// name or a /var -> /private/var link must not make the port hand off.)
func ptResolveLoose(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	tail := ""
	dir := abs
	for {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			if tail == "" {
				return real
			}
			return filepath.Join(real, tail)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs
		}
		if tail == "" {
			tail = filepath.Base(dir)
		} else {
			tail = filepath.Join(filepath.Base(dir), tail)
		}
		dir = parent
	}
}

func ptNormcase(p string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(strings.ReplaceAll(p, "/", `\`))
	}
	return p
}

// ptReadDirUnsorted lists a directory in os.scandir order.
func ptReadDirUnsorted(dir string) ([]fs.DirEntry, error) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.ReadDir(-1)
}

func ptSweepLockCandidates(root string, now float64) {
	locks := filepath.Join(root, ".locks")
	entries, err := ptReadDirUnsorted(locks)
	if err != nil {
		return
	}
	for _, e := range entries {
		var cutoff float64
		switch {
		case strings.Contains(e.Name(), ".lease.candidate-"):
			cutoff = now - 10.25
		case strings.Contains(e.Name(), ".lease.reclaim-"):
			cutoff = now - 300.0
		default:
			continue
		}
		p := filepath.Join(locks, e.Name())
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		if float64(st.ModTime().UnixNano())/1e9 < cutoff {
			_ = os.Remove(p)
		}
	}
}

func ptSessionActive(dir string, now float64) bool {
	grace := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_ACTIVE_GRACE_SECONDS", 86_400)
	marker := filepath.Join(dir, ".active")
	st, err := os.Lstat(marker)
	if err != nil {
		return false // is_symlink()/is_file() False on a missing marker
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return false
	}
	return now-float64(st.ModTime().UnixNano())/1e9 <= float64(grace)
}

// ptTreeUsage is _archive_tree_usage.
func ptTreeUsage(dir string) (int64, int64) {
	var files, total int64
	var walk func(d string)
	walk = func(d string) {
		entries, err := ptReadDirUnsorted(d)
		if err != nil {
			return
		}
		for _, e := range entries {
			p := filepath.Join(d, e.Name())
			st, err := os.Lstat(p)
			if err != nil {
				continue
			}
			if st.IsDir() {
				walk(p)
				continue
			}
			if st.Mode().IsRegular() {
				files++
				total += st.Size()
			}
		}
	}
	walk(dir)
	return files, total
}

type ptEntry struct {
	mtime float64
	path  string
	size  int64
}

// ptPruneEntries is _prune_session_entries.
func ptPruneEntries(dir string, cutoff *float64, filesNeeded, bytesNeeded int64) {
	all, err := ptReadDirUnsorted(dir)
	if err != nil {
		return
	}
	var entries []ptEntry
	for _, e := range all {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue // Path.glob("*.json"), hidden names included
		}
		p := filepath.Join(dir, e.Name())
		st, err := os.Lstat(p)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		entries = append(entries, ptEntry{float64(st.ModTime().UnixNano()) / 1e9, p, st.Size()})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].mtime < entries[j].mtime })
	var removedFiles, removedBytes int64
	removedAny := false
	for _, e := range entries {
		expired := cutoff != nil && e.mtime < *cutoff
		needed := removedFiles < max(0, filesNeeded) || removedBytes < max(0, bytesNeeded)
		if !expired && !needed {
			continue
		}
		if os.Remove(e.path) == nil {
			removedFiles++
			removedBytes += e.size
			removedAny = true
		}
	}
	if !removedAny {
		return
	}
	manifest := filepath.Join(dir, "manifest.jsonl")
	st, err := os.Lstat(manifest)
	if err != nil || !st.Mode().IsRegular() {
		return
	}
	retained := map[string]bool{}
	if left, err := ptReadDirUnsorted(dir); err == nil {
		for _, e := range left {
			if strings.HasSuffix(e.Name(), ".json") {
				retained[strings.TrimSuffix(e.Name(), ".json")] = true
			}
		}
	}
	raw, err := os.ReadFile(manifest)
	if err != nil {
		return
	}
	var lines []string
	for _, line := range pySplitlines(strings.ReplaceAll(string(raw), "\r\n", "\n")) {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil || rec == nil {
			continue
		}
		if id, ok := rec["tool_use_id"].(string); ok && retained[id] {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		_ = os.Remove(manifest)
		return
	}
	tmp, err := os.CreateTemp(dir, ".manifest.*.tmp")
	if err != nil {
		return
	}
	nl := ptTextNewline()
	_, werr := tmp.WriteString(strings.Join(lines, nl) + nl)
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return
	}
	_ = os.Chmod(tmp.Name(), 0o600)
	if os.Rename(tmp.Name(), manifest) != nil {
		os.Remove(tmp.Name())
	}
}

type ptSessionUsage struct {
	mtime        float64
	root, dir    string
	files, bytes int64
	protected    bool
}

// ptCleanupOldArchives is cleanup_old_archives(skip_session_id=sid).
func ptCleanupOldArchives(roots []string, skipSID string) {
	maxAge := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS", 24)
	maxFiles := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_MAX_FILES", 1000)
	maxBytes := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_MAX_BYTES", 104_857_600)
	now := ptNow()
	cutoff := now - float64(maxAge*3600)
	var sessions []ptSessionUsage
	for _, root := range roots {
		st, err := os.Lstat(root)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		ptSweepLockCandidates(root, now)
		cands, err := ptReadDirUnsorted(root)
		if err != nil {
			continue
		}
		for _, e := range cands {
			name := e.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			dir := filepath.Join(root, name)
			dst, err := os.Lstat(dir)
			if err != nil || dst.Mode()&os.ModeSymlink != 0 || !dst.IsDir() {
				continue
			}
			protected := name == skipSID || ptSessionActive(dir, now)
			mtime := float64(dst.ModTime().UnixNano()) / 1e9
			lease := filepath.Join(root, ".locks", name+".lease")
			if protected {
				l := newPtLease(lease, 0, true)
				if l.acquire() {
					ptPruneEntries(dir, &cutoff, 0, 0)
					l.release()
				}
			} else if mtime < cutoff {
				l := newPtLease(lease, 0, true)
				if l.acquire() {
					gone := false
					if !ptSessionActive(dir, ptNow()) {
						_ = os.RemoveAll(dir)
						_, err := os.Lstat(dir)
						gone = err != nil
					}
					l.release()
					if gone {
						continue
					}
				}
			}
			files, bytes := ptTreeUsage(dir)
			sessions = append(sessions, ptSessionUsage{mtime, root, dir, files, bytes, protected})
		}
	}
	var totalFiles, totalBytes int64
	for _, s := range sessions {
		totalFiles += s.files
		totalBytes += s.bytes
	}
	sort.SliceStable(sessions, func(i, j int) bool { return sessions[i].mtime < sessions[j].mtime })
	for _, s := range sessions {
		overFiles := maxFiles > 0 && totalFiles > maxFiles
		overBytes := maxBytes > 0 && totalBytes > maxBytes
		if !overFiles && !overBytes {
			break
		}
		l := newPtLease(filepath.Join(s.root, ".locks", filepath.Base(s.dir)+".lease"), 0, true)
		if !l.acquire() {
			continue
		}
		if s.protected {
			bf, bb := ptTreeUsage(s.dir)
			var fn, bn int64
			if maxFiles > 0 {
				fn = max(0, totalFiles-maxFiles)
			}
			if maxBytes > 0 {
				bn = max(0, totalBytes-maxBytes)
			}
			ptPruneEntries(s.dir, nil, fn, bn)
			af, ab := ptTreeUsage(s.dir)
			totalFiles -= max(0, bf-af)
			totalBytes -= max(0, bb-ab)
			l.release()
			continue
		}
		if !ptSessionActive(s.dir, ptNow()) {
			_ = os.RemoveAll(s.dir)
			if _, err := os.Lstat(s.dir); err != nil {
				totalFiles -= s.files
				totalBytes -= s.bytes
			}
		}
		l.release()
	}
}

// ptArchiveRoots is _archive_roots().
func ptArchiveRoots() ([]string, bool) {
	cands, ok := ptSnapshotCandidates()
	if !ok {
		return nil, false
	}
	seen := map[string]bool{}
	var roots []string
	for _, c := range cands {
		root := filepath.Join(c, "tool-archive")
		k := ptNormcase(ptResolveLoose(root))
		if !seen[k] {
			seen[k] = true
			roots = append(roots, root)
		}
	}
	return roots, true
}
