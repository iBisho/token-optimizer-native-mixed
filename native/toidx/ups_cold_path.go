package main

// ups_cold_path.go: continuity._confine_transcript_path for the cold guard,
// with Path.resolve()'s non-strict behaviour: a transcript that does not exist
// yet (the first prompt of a session, before the host wrote the file) resolves
// to its parent's real path plus the missing tail instead of failing.

import (
	"os"
	"path/filepath"
	"strings"
)

// upsResolveNonStrict is Path.resolve(strict=False) for an absolute path:
// symlinks are resolved for the longest existing prefix, the rest is appended.
func upsResolveNonStrict(abs string) (string, bool) {
	var tail []string
	cur := abs
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r, true
		} else if !os.IsNotExist(err) {
			return "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// upsConfineTranscript is _confine_transcript_path(path): the resolved path,
// or ok=false for None (a symlink, or a path outside <claude dir>/projects).
func (e *ptQEnv) upsConfineTranscript(p string) (string, bool) {
	if strings.HasPrefix(p, "~") {
		ptQFail("transcript path with ~ (expanduser)")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false // OSError in resolve(): None
	}
	if li, err := os.Lstat(abs); err == nil && li.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	resolved, ok := upsResolveNonStrict(abs)
	if !ok {
		ptQFail("transcript path that does not resolve")
	}
	rootRaw := filepath.Join(e.claudeDir, "projects")
	root, ok := upsResolveNonStrict(rootRaw)
	if !ok {
		ptQFail("projects directory that does not resolve")
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return resolved, true
}
