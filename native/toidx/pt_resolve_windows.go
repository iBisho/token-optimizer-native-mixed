//go:build windows

package main

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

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
