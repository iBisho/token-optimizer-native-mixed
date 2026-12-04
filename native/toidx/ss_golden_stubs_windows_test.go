package main

import (
	"os"
	"testing"
)

// ssTestStubSpawnsOS stubs the spawn seams of the Windows-only blocks.
func ssTestStubSpawnsOS(t *testing.T) {
	t.Helper()
	oldDmn := ssDmnSpawn
	ssDmnSpawn = func([]string, []string, string) bool { return true }
	t.Cleanup(func() { ssDmnSpawn = oldDmn })
	oldMisc := ssMiscSpawn
	ssMiscSpawn = func([]string, []string, string) bool { return true }
	t.Cleanup(func() { ssMiscSpawn = oldMisc })
	oldFlags := ssMiscSpawnFlags
	ssMiscSpawnFlags = func(argv, env []string, cwd string, flags uint32, out *os.File) (int, error) { return 4242, nil }
	t.Cleanup(func() { ssMiscSpawnFlags = oldFlags })
}
