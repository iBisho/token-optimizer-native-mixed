//go:build !windows

package main

// pt_quality_fstat_other.go: the project targets Windows only; elsewhere the
// transcript parser and status telemetry hand off to Python.

import (
	"math/big"
	"os"
)

func ptQFstat(*os.File) (dev, ino *big.Int, size int64, ok bool) {
	ptQFail("fstat identity is only ported for Windows")
	return nil, nil, 0, false
}
