//go:build !windows

package main

import "testing"

// ssTestStubSpawnsOS: the Windows-only blocks are not compiled here.
func ssTestStubSpawnsOS(t *testing.T) { t.Helper() }
