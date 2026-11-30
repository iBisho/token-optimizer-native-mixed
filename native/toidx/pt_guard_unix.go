//go:build linux || darwin || freebsd || netbsd || openbsd

package main

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// ptOpenGuard is session_store_guard.connect's shared flock on
// "<db>.guard" (O_RDWR|O_CREAT|O_NOFOLLOW, 0600), retried every 10 ms until
// timeout. nil, nil when the filesystem has no flock (Python then connects
// without a guard).
func ptOpenGuard(dbPath string, timeout time.Duration) (*os.File, error) {
	p := dbPath + ".guard"
	fd, err := syscall.Open(p, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &pyDBError{class: "OSError", msg: err.Error(), err: err}
	}
	f := os.NewFile(uintptr(fd), p)
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Flock(fd, syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if errors.Is(err, syscall.EWOULDBLOCK) {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				f.Close()
				return nil, &pyDBError{class: "OperationalError", msg: "session store cleanup lock timed out"}
			}
			time.Sleep(min(10*time.Millisecond, remaining))
			continue
		}
		f.Close()
		if errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
			return nil, nil
		}
		return nil, &pyDBError{class: "OSError", msg: err.Error(), err: err}
	}
}
