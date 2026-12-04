package main

// ss_eh_settings.go: the settings.json blocks of lifecycle.run_ensure_health
// (4755): self_heal, cleanup_period, hook_heal, stale_paths,
// statusline_stable, statusline_dangling, malformed_hooks, quality_bar. Each
// keeps its Python try/except: the stderr notice on the same condition, the
// rest swallowed. A repair this port does not reproduce hands off (ptQFail).

import (
	"encoding/json"
	"math"
	"strconv"
	"time"
)

func init() {
	ssEHRegister("self_heal", ssEHSelfHeal)
	ssEHRegister("cleanup_period", ssEHCleanupPeriod)
	ssEHRegister("hook_heal", ssEHHookHeal)
	ssEHRegister("stale_paths", ssEHStalePaths)
	ssEHRegister("statusline_stable", ssEHStatuslineStable)
	ssEHRegister("statusline_dangling", ssEHStatuslineDangling)
	ssEHRegister("malformed_hooks", ssEHMalformedHooks)
	ssEHRegister("quality_bar", ssEHQualityBar)
}

// ssEHSelfHeal: `try: _maybe_self_heal_settings() except Exception: pass`.
func ssEHSelfHeal(c *ssCtx) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(ssHealAbort); !ok {
				panic(r)
			}
		}
	}()
	ssMaybeSelfHealSettings(c)
}

// ssEHCleanupPeriod: cleanupPeriodDays=99999 when unset (not lean).
func ssEHCleanupPeriod(c *ssCtx) {
	if c.lean {
		return
	}
	data, ok := ssSettingsReadForWrite(c)
	if !ok || len(data) == 0 || ssObjHas(data, "cleanupPeriodDays") {
		return
	}
	nd := pyObjSet(ssObjCopy(data), "cleanupPeriodDays", json.Number("99999"))
	if ssWriteSettingsAtomic(c, nd) {
		c.Warn("  [Token Optimizer] Set cleanupPeriodDays=99999 (preserves transcripts for trends)\n")
	} else {
		c.Warn("  [Token Optimizer] cleanupPeriodDays was not changed (settings.json locked or refused).\n")
	}
}

// ssPyIntOrZero is int(v or 0); ok=false where Python raises (the block's
// blanket except then ends it).
func ssPyIntOrZero(v any) (int64, bool) {
	if !ptQTruthy(v) {
		return 0, true
	}
	switch x := v.(type) {
	case bool:
		return 1, true
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(pyIntRepr(x), 10, 64)
			if err != nil {
				ptQFail("int_flag_out_of_range")
			}
			return n, true
		}
		f := pyFloatOf(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		if math.Abs(f) > 9e18 {
			ptQFail("int_flag_out_of_range")
		}
		return int64(f), true
	case float64:
		return 0, false // NaN / inf
	case string:
		n, valid, sure := pyIntStr(x)
		if !sure {
			ptQFail("int_of_str_unsure")
		}
		return n, valid
	}
	return 0, false
}

// ssEHHookHeal: the 24h hook heal (not lean).
func ssEHHookHeal(c *ssCtx) {
	if c.lean {
		return
	}
	last, ok := ssPyIntOrZero(c.readConfigFlag("last_hook_heal_check", json.Number("0")))
	if !ok {
		return
	}
	now := time.Now().Unix()
	if now-last <= 86400 {
		return
	}
	ssFossilProbe(c)
	installed, err := ssPluginInstalled(c)
	if err != nil {
		return
	}
	if !installed {
		// _should_skip_self_heal_hooks + setup_all_hooks (script installs).
		ptQFail("hook_heal_setup_all_hooks")
	}
	removed, err := ssCleanupDuplicatePluginHooks(c)
	if err != nil {
		return
	}
	if removed > 0 {
		c.Warn("  [Token Optimizer] Removed " + itoa(removed) + " duplicate hook(s) from settings.json. Restart to apply.\n")
	}
	c.writeConfigFlag("last_hook_heal_check", json.Number(strconv.FormatInt(now, 10)))
}

func ssEHStalePaths(c *ssCtx) {
	if n := ssFixStaleSettingsPaths(c); n > 0 {
		c.Warn("  [Token Optimizer] Fixed " + itoa(n) + " stale plugin path(s) in settings.json\n")
	}
}

func ssEHStatuslineStable(c *ssCtx) {
	did, err := ssMigrateStatuslineToStable(c)
	if err != nil {
		c.Warn("  [Token Optimizer] statusLine path migration failed: " + err.Error() + "\n")
		return
	}
	if did {
		c.Warn("  [Token Optimizer] Migrated statusLine to stable path\n")
	}
}

func ssEHStatuslineDangling(c *ssCtx) {
	if ssHealDanglingStatusline(c) {
		c.Warn("  [Token Optimizer] Re-pointed a statusLine that ran a missing statusline.js\n")
	}
}

func ssEHMalformedHooks(c *ssCtx) {
	if n := ssFixMalformedHookCommands(c); n > 0 {
		c.Warn("  [Token Optimizer] Removed " + itoa(n) + " malformed hook(s) from settings.json. Restart to apply.\n")
	}
}

// ssEHQualityBar: the quality bar statusLine / cache-hook self-heal (not
// lean). Wherever setup_quality_bar would run, the hook hands off.
func ssEHQualityBar(c *ssCtx) {
	if c.lean {
		return
	}
	fail := func(err error) {
		c.Warn("  [Token Optimizer] quality bar setup failed: " + err.Error() + "\n")
	}
	disabled := c.readConfigFlag("quality_bar_disabled", false)
	isPlugin := ssIsRunningFromPluginCache(c)
	if !isPlugin {
		inst, err := ssPluginInstalled(c)
		if err != nil {
			fail(err)
			return
		}
		isPlugin = inst
	}
	sp := ssSettingsPath(c)
	if ptQTruthy(disabled) || !ssIsRegular(sp) {
		return
	}
	f := ptQReadJSON(sp, false)
	switch f.state {
	case ptQFileReadError, ptQFileNotRegular, ptQFileMissing:
		fail(ssPyExc{"[Errno 13] Permission denied: '" + sp + "'"})
		return
	case ptQFileBadUTF8, ptQFileBadJSON:
		return // settings = None: skipped silently
	}
	settings, isObj := f.v.(pyObj)
	if !isObj {
		return
	}
	hasStatusline := ptQTruthy(ptQGet(settings, "statusLine", nil))
	if isPlugin {
		if !hasStatusline {
			ptQFail("quality_bar_setup_plugin_statusline")
		}
		return
	}
	slv := ptQGet(settings, "statusLine", nil)
	if !ptQTruthy(slv) {
		slv = pyObj{}
	}
	sl, isObj := slv.(pyObj)
	if !isObj {
		fail(ssNoAttr(slv, "get"))
		return
	}
	cmd := ptQGet(sl, "command", "")
	if !ptQTruthy(cmd) {
		cmd = ""
	}
	ours := ssStatuslineCmdIsOurs(cmd)
	hv := ptQGet(settings, "hooks", pyObj{})
	hooks, isObj := hv.(pyObj)
	if !isObj {
		fail(ssNoAttr(hv, "get"))
		return
	}
	present, err := ssQualityCacheHookPresent(ptQGet(hooks, "UserPromptSubmit", []any{}))
	if err != nil {
		fail(ssPyExc{"'" + ssPyTypeName(ptQGet(hooks, "UserPromptSubmit", nil)) + "' object is not iterable"})
		return
	}
	if hasStatusline && !ours && present {
		ptQFail("quality_bar_restore_statusline") // setup_quality_bar(force=True)
	}
	if !hasStatusline || !present {
		ptQFail("quality_bar_setup") // setup_quality_bar(quiet=True)
	}
}
