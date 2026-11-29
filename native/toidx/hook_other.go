//go:build !windows

package main

import (
	"errors"
	"io/fs"
)

// The hook front door is Windows-only for now: on POSIX, run.py stamps the
// Stop hook's parent start time (process_identity), which is not ported.
func hookPlatformSupported() bool { return false }

func privateFile(string, fs.FileInfo) bool { return false }

func stdoutIsConsole() bool { return false }

func spawnWait(string, []string, []string, int) (int, error) {
	return 0, errors.New("hook front door: unsupported platform")
}
