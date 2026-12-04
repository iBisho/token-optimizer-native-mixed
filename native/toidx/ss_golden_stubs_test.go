package main

import "testing"

// ssTestStubSpawns replaces every detached-process spawn the SessionStart steps
// can start (the daemon-revive child, the dashboard self-heal, the usage
// recommendations refresh, the code map index warm, the update installer, ...)
// with a stub that reports success, so a replay never starts a real process.
// Each step file adds its own spawn variable here when it gets one; the
// Windows-only seams are in ss_golden_stubs_windows_test.go.
func ssTestStubSpawns(t *testing.T) {
	t.Helper()
	oldCodemap := ssCodemapSpawn
	ssCodemapSpawn = func([]string, []string, string) bool { return true }
	t.Cleanup(func() { ssCodemapSpawn = oldCodemap })
	ssTestStubSpawnsOS(t)
}
