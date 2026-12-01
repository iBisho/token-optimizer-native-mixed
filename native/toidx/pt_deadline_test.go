package main

import (
	"bytes"
	"sync/atomic"
	"testing"
	"time"
)

// ptDeadlineFired counts runner deadlines that fired inside tests (a slow
// machine); the run then simply continues instead of exiting the binary.
var ptDeadlineFired atomic.Int64

func init() {
	ptDeadlineExit = func() { ptDeadlineFired.Add(1) }
	// No fair-share handler skips on a slow test machine (see ptRunnerTotal).
	ptRunnerTotal = 600
}

func TestPtDeadlineExitIsInertInTests(t *testing.T) {
	var errb bytes.Buffer
	before := ptDeadlineFired.Load()
	d := startPtDeadline(0.01, &errb)
	defer d.cancel()
	deadline := time.Now().Add(5 * time.Second)
	for ptDeadlineFired.Load() == before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ptDeadlineFired.Load() == before {
		t.Fatal("the deadline did not fire")
	}
}
