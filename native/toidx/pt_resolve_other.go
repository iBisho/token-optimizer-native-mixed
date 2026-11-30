//go:build !windows

package main

import (
	"path"
	"path/filepath"
	"strings"
)

// ptCatBaseDir is parse_unranged_cat's starting directory (the cwd as is).
func ptCatBaseDir(cwd string) (string, bool) { return cwd, true }

// ptCatPathUnusable: only Windows gives up on a POSIX-rooted path.
func ptCatPathUnusable(string) bool { return false }

// ptResolveBashPath is pipe_file_compress._resolve_bash_path on POSIX:
// (path, found, ok); ok=false for ~ and a leading // (posixpath keeps it).
func ptResolveBashPath(target, cwd string) (string, bool, bool) {
	if strings.HasPrefix(target, "~") || strings.HasPrefix(target, "//") {
		return "", false, false
	}
	if strings.HasPrefix(target, "/") {
		return path.Clean(target), true, true
	}
	if cwd == "" {
		return "", false, true
	}
	if strings.HasPrefix(cwd, "//") {
		return "", false, false
	}
	return path.Clean(cwd + "/" + target), true, true
}

// ptResolveExisting is str(Path(p).resolve()) (os.path.realpath) for an
// existing absolute path without "." or ".." parts.
func ptResolveExisting(p string) (string, bool) {
	if !filepath.IsAbs(p) {
		return "", false
	}
	for _, part := range pathParts(p) {
		if part == ".." || part == "." {
			return "", false
		}
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	return real, true
}
