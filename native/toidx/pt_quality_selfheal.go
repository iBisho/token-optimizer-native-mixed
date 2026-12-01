package main

// pt_quality_selfheal.go: quality_cache_gate._quality_cache_self_heal
// (skills/token-optimizer/scripts/quality_cache_gate.py 290-316), run on a
// due tick before quality_cache (slice B4g, posttool-spec.md section 13),
// with lifecycle._is_running_from_plugin_cache (2412), _is_plugin_installed
// (788) and _is_running_from_synced_plugin (2421).
//
// A plugin install (the only way toidx's hook front door runs) returns at
// once. For a script install with config.json, quality_bar_disabled unset
// and a regular settings.json, the gate passes the WHOLE settings dict to
// _quality_cache_hook_present (which expects the UserPromptSubmit list), so
// the scan sees only top-level keys and setup_quality_bar rewrites
// settings.json on every due tick: that installer path hands off.

import (
	"os"
	"path/filepath"
	"strings"
)

// selfHealIsNoop reports whether _quality_cache_self_heal does nothing;
// it hands off (ptQFail) where setup_quality_bar would run.
func (e *ptQEnv) selfHealIsNoop(pluginRoot string) {
	measurePy := filepath.Join(pluginRoot, "skills", "token-optimizer", "scripts", "measure.py")
	resolved, err := filepath.EvalSymlinks(measurePy)
	if err != nil {
		resolved = measurePy // Path.resolve(strict=False) keeps the unresolved tail
		ptQFail("measure.py path that Path.resolve may spell differently")
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	slashed := strings.ReplaceAll(resolved, `\`, "/")
	if strings.Contains(slashed, "/plugins/cache/") {
		return
	}
	reg := ptQReadJSON(filepath.Join(e.claudeDir, "plugins", "installed_plugins.json"), false)
	switch reg.state {
	case ptQFileOK:
		// An AttributeError/TypeError here escapes _is_plugin_installed and
		// the gate swallows it: the self-heal does nothing.
		d, ok := reg.v.(pyObj)
		if !ok {
			return
		}
		switch p := ptQGet(d, "plugins", pyObj{}).(type) {
		case pyObj:
			for _, kv := range p {
				if strings.Contains(ptQLower(kv.k), "token-optimizer") {
					return
				}
			}
		case []any:
			for _, k := range p {
				s, ok := k.(string)
				if !ok {
					return
				}
				if strings.Contains(ptQLower(s), "token-optimizer") {
					return
				}
			}
		case string:
			// iterating a str yields single characters: no match
		default:
			return
		}
	case ptQFileBadUTF8:
		return // UnicodeDecodeError is not caught there: swallowed by the gate
	}
	if strings.Contains(slashed, "/plugins/synced/") {
		return
	}
	cfgPath := e.configPath()
	if !ptQExists(cfgPath) {
		return
	}
	cfg := ptQReadJSON(cfgPath, false)
	if cfg.state == ptQFileOK {
		d, ok := cfg.v.(pyObj)
		if !ok {
			return // .get on a non-dict raises; the gate swallows it
		}
		if ptQTruthy(ptQGet(d, "quality_bar_disabled", nil)) {
			return
		}
	}
	settings := filepath.Join(e.claudeDir, "settings.json")
	if st, err := os.Stat(settings); err != nil || !st.Mode().IsRegular() {
		return
	}
	s := ptQReadJSON(settings, false)
	if s.state != ptQFileOK {
		return
	}
	ptQFail("setup_quality_bar would rewrite settings.json (script install self-heal)")
}
