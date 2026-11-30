//go:build !windows

package main

import "path/filepath"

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
