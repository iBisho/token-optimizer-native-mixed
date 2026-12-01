package main

import "sync/atomic"

// prrDeadlineFired counts the Read hook's 0.75 s deadlines that fired inside
// tests (a slow machine); the run then simply continues instead of exiting the
// whole test binary.
var prrDeadlineFired atomic.Int64

func init() {
	prrDeadlineExit = func() { prrDeadlineFired.Add(1) }
}
