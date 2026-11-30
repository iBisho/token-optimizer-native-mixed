//go:build windows

package main

import (
	"io/fs"
	"strconv"

	"golang.org/x/sys/windows"
)

// ptFileInfoByPath is GetFileInformationByHandle on p (no link following,
// like os.lstat on a regular file).
func ptFileInfoByPath(p string) (windows.ByHandleFileInformation, bool) {
	var info windows.ByHandleFileInformation
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return info, false
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return info, false
	}
	defer windows.CloseHandle(h)
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return info, false
	}
	return info, true
}

// ptStatGeneration is "{st_dev}:{st_ino}:{st_size}:{st_mtime_ns}" of path p
// (st = its lstat) as CPython reports them on Windows (volume serial, file index).
func ptStatGeneration(p string, st fs.FileInfo) string {
	tail := strconv.FormatInt(st.Size(), 10) + ":" + strconv.FormatInt(st.ModTime().UnixNano(), 10)
	if info, ok := ptFileInfoByPath(p); ok {
		ino := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)
		return strconv.FormatUint(uint64(info.VolumeSerialNumber), 10) + ":" + strconv.FormatUint(ino, 10) + ":" + tail
	}
	return "0:0:" + tail
}

// ptNlink is lstat(p).st_nlink (1 when it cannot be read).
func ptNlink(p string, _ fs.FileInfo) uint64 {
	if info, ok := ptFileInfoByPath(p); ok {
		return uint64(info.NumberOfLinks)
	}
	return 1
}
