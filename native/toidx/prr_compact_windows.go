//go:build windows

package main

// prr_compact_windows.go: the Windows pieces of the context-reset marker
// publish: hook_provenance._exclusive (an msvcrt.locking byte-0 lock on a lock
// file, retried every 10 ms up to the timeout) and
// lease_candidate_cleanup.owner_is_gone.

import (
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// prrExclusive is `with _exclusive(path, timeout) as held`: held=false when the
// lock stays busy past the timeout or the lock file cannot be used. release
// must be called when held.
func prrExclusive(path string, timeout time.Duration) (held bool, release func()) {
	if _, err := os.Lstat(path); err == nil {
		if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
			return false, nil
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return false, nil
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return false, nil
	}
	deadline := time.Now().Add(timeout)
	for {
		ol := new(windows.Overlapped) // byte 0
		if windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol) == nil {
			return true, func() {
				_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, new(windows.Overlapped))
				_ = f.Close()
			}
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return false, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// prrOwnerIsGone is lease_candidate_cleanup.owner_is_gone(pid): an unknown
// answer counts as alive.
func prrOwnerIsGone(pid int64) bool {
	if pid <= 0 || pid > 0xFFFFFFFF {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return err == windows.ERROR_INVALID_PARAMETER
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil {
		return false
	}
	return code != 259 // STILL_ACTIVE
}
