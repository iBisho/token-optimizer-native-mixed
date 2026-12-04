//go:build !windows

package main

import "time"

// prrExclusive: the fork is Windows-only; elsewhere the marker lock is never held.
func prrExclusive(path string, timeout time.Duration) (held bool, release func()) {
	return false, nil
}

func prrOwnerIsGone(pid int64) bool { return false }
