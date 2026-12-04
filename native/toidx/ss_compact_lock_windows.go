//go:build windows

package main

// ss_compact_lock_windows.go: hook_provenance._exclusive(lock_path, timeout)
// on Windows: msvcrt.locking(fd, LK_NBLCK, 1) on byte 0, retried every 10 ms
// until the deadline. LockFileEx on the same byte conflicts with the CRT's
// LockFile, so a Python holder and a native one exclude each other.

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// ssResetLock takes the lock; held=false when it stayed busy until the
// deadline or the lock file is unusable (not a regular file, cannot open).
// release must be called when held.
func ssResetLock(path string, timeout time.Duration) (release func(), held bool) {
	if _, err := os.Lstat(path); err == nil {
		if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
			return nil, false
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, false
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, false
	}
	h := windows.Handle(f.Fd())
	deadline := time.Now().Add(timeout)
	for {
		err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
		if err == nil {
			return func() {
				_ = windows.UnlockFileEx(h, 0, 1, 0, new(windows.Overlapped))
				_ = f.Close()
			}, true
		}
		busy := errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
		if !busy || !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, false
		}
		time.Sleep(10 * time.Millisecond)
	}
}
