//go:build windows

package main

import (
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/windows"
)

var ptGitBashDriveRe = regexp.MustCompile(`^/([A-Za-z])(/|$)`)

// ptResolveBashPath is pipe_file_compress._resolve_bash_path on Windows
// (Git Bash /c/... drives, shell-root paths kept POSIX); ok=false for the
// shapes whose ntpath semantics are not reproduced (~, UNC, drive-relative,
// a bare backslash root).
func ptResolveBashPath(target, cwd string) (string, bool, bool) {
	if strings.HasPrefix(target, "~") || strings.HasPrefix(target, `\`) || strings.HasPrefix(target, "//") {
		return "", false, false
	}
	if m := ptGitBashDriveRe.FindStringSubmatch(target); m != nil {
		target = m[1] + ":/" + target[min(3, len(target)):]
	} else if strings.HasPrefix(target, "/") {
		return path.Clean(target), true, true
	} else if strings.HasPrefix(cwd, "/") && !strings.HasPrefix(cwd, "//") && filepath.VolumeName(target) == "" {
		return path.Clean(cwd + "/" + target), true, true
	}
	if vol := filepath.VolumeName(target); vol != "" && (len(vol) != 2 || len(target) == 2 || (target[2] != '/' && target[2] != '\\')) {
		return "", false, false // UNC or drive-relative
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target), true, true
	}
	if cwd == "" {
		return "", false, true
	}
	if strings.HasPrefix(cwd, `\\`) || strings.HasPrefix(cwd, "//") || (filepath.VolumeName(cwd) != "" && !filepath.IsAbs(cwd)) {
		return "", false, false
	}
	return filepath.Clean(filepath.Join(cwd, target)), true, true
}

// ptCatBaseDir is parse_unranged_cat's starting directory: on Windows a
// Git Bash cwd is resolved first (`_resolve_bash_path(cwd, "") or cwd`).
func ptCatBaseDir(cwd string) (string, bool) {
	if cwd == "" {
		return "", true
	}
	p, found, ok := ptResolveBashPath(cwd, "")
	if !ok {
		return "", false
	}
	if found && p != "" {
		return p, true
	}
	return cwd, true
}

// ptCatPathUnusable: try_bash_reread_unchanged gives up on a POSIX-rooted
// path on Windows (a Git Bash shell root such as /tmp).
func ptCatPathUnusable(p string) bool { return strings.HasPrefix(p, "/") }

// ptResolveExisting is str(Path(p).resolve()) for an existing, absolute,
// local path on Windows: ntpath.realpath takes GetFinalPathNameByHandleW
// (normalized, DOS volume name) and drops the \\?\ prefix. UNC and device
// paths, relative paths and missing files: ok=false.
func ptResolveExisting(p string) (string, bool) {
	if !filepath.IsAbs(p) || strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		return "", false
	}
	for _, part := range pathParts(p) {
		if part == ".." || part == "." {
			return "", false
		}
	}
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", false
	}
	h, err := windows.CreateFile(name, 0, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 512)
	for {
		// FILE_NAME_NORMALIZED | VOLUME_NAME_DOS == 0, CPython's flags.
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", false
		}
		if int(n) < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]uint16, n+1)
	}
	out := windows.UTF16ToString(buf)
	switch {
	case strings.HasPrefix(out, `\\?\UNC\`):
		return "", false
	case strings.HasPrefix(out, `\\?\`):
		out = out[4:]
	}
	if len(out) < 3 || out[1] != ':' || out[2] != '\\' {
		return "", false
	}
	return out, true
}
