//go:build !windows

package main

import "time"

// ssResetLock: the fork is Windows-only; elsewhere the lock is never held,
// which mark_context_reset reports as "lock busy" (the marker is not updated).
func ssResetLock(string, time.Duration) (func(), bool) { return nil, false }
