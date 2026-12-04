//go:build windows

package main

// ss_eh_daemon_windows.go: the dashboard-daemon / scheduler blocks of
// run_ensure_health (skills/token-optimizer/scripts/_measure/lifecycle.py),
// registered with ssEHRegister:
//
//	daemon_revive_first lifecycle._ensure_health_daemon_revive_first
//	lean                _lean = _remote_lean_profile()
//	daemon_update       the daemon-script auto-update block
//	daemon_ensure       daemon._ensure_dashboard_daemon + its three notices
//	keepwarm_repair     cache_policy.keepwarm_scheduler_repair
//	keepwarm_plist      lifecycle._heal_keepwarm_plist_path
//	console_flash       daemon._heal_windows_console_flash
//
// The steady state (healthy daemon, current script, nothing to repair) is
// native. A repair that has to regenerate the daemon script, restart or
// install the Scheduled Task, or re-register its action is handed to Python
// (ptQFail) BEFORE this port writes anything that Python's own run of the
// block would then read differently (the throttle stamps).

import (
	"os"
	"path/filepath"
	"strings"
)

func init() {
	ssEHRegister("daemon_revive_first", ssEHDaemonReviveFirst)
	ssEHRegister("lean", func(c *ssCtx) { c.lean = ssDmnRemoteLean(c) })
	ssEHRegister("daemon_update", ssEHDaemonUpdate)
	ssEHRegister("daemon_ensure", ssEHDaemonEnsure)
	ssEHRegister("keepwarm_repair", ssEHKeepwarmRepair)
	ssEHRegister("keepwarm_plist", ssEHKeepwarmPlist)
	ssEHRegister("console_flash", ssEHConsoleFlash)
}

// ssEHDaemonReviveFirst is _ensure_health_daemon_revive_first(): fire a
// detached `pythonw measure.py daemon-revive` child (stdio DEVNULL, the hook
// process's environment and cwd) unless remote-lean or sandboxed.
func ssEHDaemonReviveFirst(c *ssCtx) {
	if ssDmnRemoteLean(c) || ssDmnSandboxed(c) {
		return // noop-remote / noop-sandbox
	}
	if c.interp == "" {
		ptQFail("unknown interpreter for the daemon-revive spawn")
	}
	argv := []string{stDetachedPython(c.interp), ssDmnMeasurePy(c), "daemon-revive"}
	var env []string
	if len(c.plan.env) > 0 {
		env = append([]string(nil), c.plan.env...)
	}
	if !ssDmnSpawn(argv, env, "") {
		stLogSpawnFailure(c.snap, "SessionStart daemon-revive spawn failed")
	}
}

// ssEHDaemonUpdate is the daemon-script auto-update block: a
// dashboard-server.py (plugin-data SNAPSHOT_DIR or the legacy
// ~/.claude/_backups/token-optimizer) that lacks this build's version marker
// needs the regen + restart, which this port hands to Python.
func ssEHDaemonUpdate(c *ssCtx) {
	if ssDmnSandboxed(c) || c.lean {
		return // candidate_paths = set()
	}
	paths := []string{filepath.Join(c.snap, ssDmnScriptName)}
	if legacy := filepath.Join(c.home, "_backups", "token-optimizer", ssDmnScriptName); legacy != paths[0] {
		paths = append(paths, legacy)
	}
	marker := ""
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			continue // Path.exists() False
		}
		data, err := os.ReadFile(p)
		if err != nil {
			continue // OSError: continue
		}
		if marker == "" {
			marker = `TOKEN_OPTIMIZER_DAEMON_VERSION = "` + ssDmnVersion(c) + `"`
		}
		// An ASCII marker is found in the raw bytes exactly when it is found
		// in the errors="replace" text.
		if !strings.Contains(string(data), marker) {
			// _generate_daemon_script + the atomic writes to both paths +
			// _daemon_install_lock + _restart_dashboard_daemon /
			// _apply_daemon_restart_outcome (incl. the `return` out of
			// run_ensure_health when no path is writable).
			ptQFail("daemon_update_refresh")
		}
	}
}

// ssEHDaemonEnsure is _ensure_dashboard_daemon() and run_ensure_health's
// handling of its result. Native: every no-op outcome, the marker clear on a
// verified-live daemon, and the noop-install-failed systemMessage. A due
// install / restart (not throttled) goes to Python.
func ssEHDaemonEnsure(c *ssCtx) {
	if ssDmnSandboxed(c) || ssDmnRemoteLean(c) {
		return // noop-sandbox / noop-remote
	}
	if ptQTruthy(c.readConfigFlag("daemon_disabled", false)) {
		return // noop-disabled
	}
	if ssDmnMarkerPresent(c) {
		if ssDmnVerifyPort() {
			ssDmnClearMarker(c)
			return // noop-healthy
		}
		reason, ok := ssDmnInstallFailedReason(c)
		if !ok || reason == "" { // `_mk_reason or 'reason unknown'`
			reason = "reason unknown"
		}
		c.Print(pyDumps(pyObj{{"systemMessage",
			"  [Token Optimizer] Dashboard daemon self-heal disabled: " +
				"install failed permanently (" + reason + "). " +
				"Retry: " + ssDmnMeasureCLI(c) + " setup-daemon"}}, true, false))
		return // noop-install-failed
	}
	installed := ssDmnServiceInstalled()
	alive := ssDmnVerifyPort()
	if installed && alive {
		return // noop-healthy
	}
	// A repair is due: _scheduler_install_refused() (noop-sandbox) and the
	// attempt throttle (noop-throttled) both end silently and write nothing,
	// so a throttled attempt is answered here whatever the job check says.
	if ssDmnThrottled(c, "last_daemon_ensure_attempt") {
		return
	}
	// The stamp, then _restart_dashboard_daemon / _install_task_scheduler_daemon
	// ("installed" / "restarted" / "restart-stale" notices).
	ptQFail("daemon_ensure_repair")
}

// ssEHKeepwarmRepair is keepwarm_scheduler_repair(). On Windows every outcome
// is a silent no-op: no marker -> noop-no-marker; a marker -> the read-only
// consent gate, then noop-gate / noop-unowned / noop-fresh (the repair itself
// is macOS-only, `_normalized_platform() != "Darwin"` -> noop-gate). None of
// them prints or writes, so nothing is left to do here.
func ssEHKeepwarmRepair(c *ssCtx) {}

// ssEHKeepwarmPlist is _heal_keepwarm_plist_path(): a macOS LaunchAgent plist
// rewrite. On Windows the plist (~/Library/LaunchAgents/
// com.token-optimizer.keepwarm.plist) never exists, so the heal is False;
// one that does exist goes to Python (plistlib).
func ssEHKeepwarmPlist(c *ssCtx) {
	if ssDmnSandboxed(c) {
		return
	}
	home, ok := ptHome()
	if !ok {
		ptQFail("home for the keep-warm plist")
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", "com.token-optimizer.keepwarm.plist")
	if st, err := os.Stat(plist); err == nil && st.Mode().IsRegular() {
		ptQFail("keepwarm_plist_present")
	}
}

// ssEHConsoleFlash is _heal_windows_console_flash(): rewrite an outdated
// dashboard-launcher.cmd (plugin-data and legacy dirs) in place, and once per
// ensure-throttle window look at the Scheduled Task's action. A task whose
// action still needs re-registering (console flasher or dead interpreter
// path, heal not throttled) goes to Python before any write.
func ssEHConsoleFlash(c *ssCtx) {
	if ssDmnResurrectionBlocked(c) {
		return
	}
	taskDue := ssDmnNowS()-ssDmnFlagFloat(c, "last_windows_task_action_check") >= ssDmnThrottleS(c)
	if taskDue && ssDmnTaskHealDue(c) {
		// The stamp, then _heal_windows_task_action(stop_first=True, throttle=True).
		ptQFail("console_flash_task_heal")
	}
	healed := false
	logDir := filepath.Join(c.snap, "logs") // DAEMON_LOG_DIR
	for _, base := range []string{c.snap, filepath.Join(c.home, "_backups", "token-optimizer")} {
		if ssDmnHealOneShim(filepath.Join(base, ssDmnLauncherName), filepath.Join(base, ssDmnScriptName), logDir) {
			healed = true
		}
	}
	if taskDue {
		c.writeConfigFlag("last_windows_task_action_check", ssDmnNow().Unix())
	}
	if healed {
		c.Warn("  [Token Optimizer] Healed Windows daemon launcher, console flashing removed\n")
	}
}

// ssDmnFlagFloat is float(_read_config_flag(key, 0) or 0), 0.0 where float()
// raises.
func ssDmnFlagFloat(c *ssCtx, key string) float64 {
	if f, ok := ptQFloatOrZero(c.readConfigFlag(key, int64(0))); ok {
		return f
	}
	return 0
}

// ssDmnTaskHealDue: _heal_windows_task_action(stop_first=True, throttle=True)
// would get past its read-only gates (registered, enabled, a console flasher
// or dead action with something better to migrate to, the flash-heal attempt
// throttle). The job-ownership check (_scheduler_install_refused) is left to
// Python: it only matters once the heal is due.
func ssDmnTaskHealDue(c *ssCtx) bool {
	command, has, enabled := ssDmnTaskAction()
	if !has || enabled == 0 {
		return false
	}
	flasher, dead := ssDmnIsConsoleFlasher(command), ssDmnIsDeadPath(command)
	if !flasher && !dead {
		return false
	}
	if flasher && !dead && !ssDmnHasGUIPython(c.interp) {
		return false
	}
	return !ssDmnThrottled(c, "last_daemon_flash_heal_attempt")
}
