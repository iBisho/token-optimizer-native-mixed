//go:build !(linux || darwin || freebsd || netbsd || openbsd)

package main

import (
	"os"
	"time"
)

// ptOpenGuard: no fcntl (Windows), session_store_guard connects without a guard.
func ptOpenGuard(string, time.Duration) (*os.File, error) { return nil, nil }
