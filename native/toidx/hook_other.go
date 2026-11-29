//go:build !windows

package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
)

// The hook front door is Windows-only for now: on POSIX, run.py stamps the
// Stop hook's parent start time (process_identity), which is not ported.
func hookPlatformSupported() bool { return false }

func privateFile(string, fs.FileInfo) bool { return false }

func stdoutIsConsole() bool { return false }

func hookStdin() *os.File { return nil }

func stdinEOF(err error) bool { return errors.Is(err, io.EOF) }

func spawnWait(string, []string, []string, int) (int, error) {
	return 0, errors.New("hook front door: unsupported platform")
}

func spawnWaitFed(string, []string, []string, int, func(io.WriteCloser)) (int, error) {
	return 0, errors.New("hook front door: unsupported platform")
}
