//go:build !windows

package main

// ss_eh_misc_other.go: the project targets Windows only; elsewhere the
// housekeeping blocks of ensure-health go to Python.

func init() {
	for _, key := range []string{"subagent_cache", "recs_fresh", "baseline", "dashboard_stale", "sweep_leases",
		"vscode", "win_welcome", "v5_welcome", "data_migration", "tmp_cleanup", "prune", "update_check",
		"autoupdate_nudge"} {
		ssEHRegister(key, func(*ssCtx) { ptQFail("housekeeping blocks are only ported for Windows") })
	}
}
