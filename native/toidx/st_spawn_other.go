//go:build !windows

package main

// st_spawn_other.go: the Stop / SessionEnd port is Windows only (the hook
// front door is); these stubs keep the package building elsewhere.

func stDetachedPython(interp string) string { return interp }

func stSpawnDetached(argv, env []string, cwd string) bool { return false }

func stLogSpawnFailure(snap, msg string) {}

func stStateLock(dir string) (held bool, release func()) { return false, nil }
