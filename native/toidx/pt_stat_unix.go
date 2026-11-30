//go:build linux || darwin || freebsd || netbsd || openbsd

package main

import (
	"io/fs"
	"strconv"
	"syscall"
)

// ptStatGeneration is "{st_dev}:{st_ino}:{st_size}:{st_mtime_ns}" of path p
// (st = its lstat).
func ptStatGeneration(_ string, st fs.FileInfo) string {
	tail := strconv.FormatInt(st.Size(), 10) + ":" + strconv.FormatInt(st.ModTime().UnixNano(), 10)
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return strconv.FormatUint(uint64(s.Dev), 10) + ":" + strconv.FormatUint(uint64(s.Ino), 10) + ":" + tail
	}
	return "0:0:" + tail
}

// ptNlink is st_nlink of st (1 when unknown).
func ptNlink(_ string, st fs.FileInfo) uint64 {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return uint64(s.Nlink)
	}
	return 1
}
