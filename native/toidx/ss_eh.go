package main

// ss_eh.go: the ensure-health subcommand of the SessionStart runner
// (sessionstart_runner._sub_ensure_health): the once-mark, then
// lifecycle._ensure_health_daemon_revive_first() and lifecycle.run_ensure_health().
//
// run_ensure_health is ~30 independent blocks, each with its own try/except,
// run in a fixed order (the order matters only where a block reads what an
// earlier one wrote). Each block is a ssStep registered under a key by its own
// ss_eh_*.go file (init() calls ssEHRegister); this file owns the order, the
// shared state (the cloud-VM "lean" profile) and the hand-off for a block that
// is not registered. A block follows Python's block exactly: its stderr
// notices go to c.Warn, its user-facing {"systemMessage": ...} lines to
// c.Print(pyDumps(...)), and anything it cannot reproduce calls ptQFail.

import "strings"

// ssEHBlocks maps a block key to its implementation.
var ssEHBlocks = map[string]ssStep{}

// ssEHRegister is called from an init() of a ss_eh_*.go file.
func ssEHRegister(key string, fn ssStep) { ssEHBlocks[key] = fn }

// ssEHOrder is run_ensure_health's block order. A key suffixed "?" runs only
// outside the cloud-VM lean profile (python: `if not _lean`).
//
//	lean            _lean = _remote_lean_profile()                    (sets c.lean)
//	self_heal       _maybe_self_heal_settings()
//	cleanup_period  cleanupPeriodDays=99999 when unset                 (not lean)
//	subagent_cache  _subagent_cache_session_start_lines()
//	recs_fresh      _recs_ensure_fresh()
//	baseline        _auto_capture_pristine_baseline()
//	dashboard_stale dashboard HTML staleness -> detached self-heal     (not lean)
//	daemon_update   daemon script auto-update (+ restart)
//	daemon_ensure   _ensure_dashboard_daemon()
//	sweep_leases    maybe_sweep_stale_leases()
//	vscode          _ensure_vscode_extension()
//	keepwarm_repair keepwarm_scheduler_repair()
//	win_welcome     v52_windows_welcome_shown notice
//	hook_heal       24h hook heal (fossils, duplicates, setup_all_hooks) (not lean)
//	v5_welcome      v5_welcome_shown banner                            (not lean)
//	stale_paths     _fix_stale_settings_paths()
//	statusline_stable _migrate_statusline_to_stable_path()
//	statusline_dangling _heal_dangling_statusline()
//	keepwarm_plist  _heal_keepwarm_plist_path()
//	console_flash   _heal_windows_console_flash()
//	malformed_hooks _fix_malformed_hook_commands()
//	data_migration  CLAUDE_PLUGIN_DATA .migrated copy
//	tmp_cleanup     settings temp files + checkpoint temp files
//	prune           quality-cache-* and read-cache/decisions pruning
//	quality_bar     quality bar statusLine / hook self-heal            (not lean)
//	update_check    daily install.sh update spawn                       (not lean)
//	autoupdate_nudge first-run auto-update tip
var ssEHOrder = []string{
	"lean", "self_heal", "cleanup_period", "subagent_cache", "recs_fresh", "baseline",
	"dashboard_stale", "daemon_update", "daemon_ensure", "sweep_leases", "vscode",
	"keepwarm_repair", "win_welcome", "hook_heal", "v5_welcome", "stale_paths",
	"statusline_stable", "statusline_dangling", "keepwarm_plist", "console_flash",
	"malformed_hooks", "data_migration", "tmp_cleanup", "prune", "quality_bar",
	"update_check", "autoupdate_nudge",
}

// ssEHDone is raised by a block (via panic(ssEHReturn{})) where Python
// `return`s out of run_ensure_health (the daemon auto-update with no writable
// path): the remaining blocks do not run.
type ssEHReturn struct{}

func init() {
	ssStepEnsureHealth = func(c *ssCtx) {
		// _sub_ensure_health
		c.markRan("ensure-health", c.in["session_id"])
		if c.budget(8, -1) < 0.1 {
			c.Warn("[Token Optimizer] insufficient time budget; skipping ensure-health\n")
			return
		}
		ssEHRun(c, "daemon_revive_first")
		func() {
			defer func() {
				if r := recover(); r != nil {
					if _, ok := r.(ssEHReturn); !ok {
						panic(r)
					}
				}
			}()
			for _, key := range ssEHOrder {
				ssEHRun(c, key)
			}
		}()
	}
}

// ssEHRun runs one registered block; an unregistered one hands the hook off.
func ssEHRun(c *ssCtx, key string) {
	fn, ok := ssEHBlocks[key]
	if !ok {
		ptQFail("eh_unported_" + strings.ReplaceAll(key, "-", "_"))
	}
	fn(c)
}
