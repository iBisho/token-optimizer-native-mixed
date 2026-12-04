//go:build !windows

package main

// ss_eh_daemon_other.go: the project targets Windows only; elsewhere the
// dashboard-daemon blocks of ensure-health go to Python.

func init() {
	for _, key := range []string{"daemon_revive_first", "lean", "daemon_update", "daemon_ensure",
		"keepwarm_repair", "keepwarm_plist", "console_flash"} {
		ssEHRegister(key, func(*ssCtx) { ptQFail("daemon blocks are only ported for Windows") })
	}
}
