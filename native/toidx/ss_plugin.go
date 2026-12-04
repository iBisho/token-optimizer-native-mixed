package main

// ss_plugin.go: the plugin-install probes of the SessionStart blocks and the
// quality-cache self-heal step:
//
//	lifecycle._is_running_from_plugin_cache  (2412)  ssIsRunningFromPluginCache
//	lifecycle._is_running_from_synced_plugin (2421)  ssIsRunningFromSyncedPlugin
//	lifecycle._is_plugin_installed           (788)   ssIsPluginInstalled / ssPluginInstalled
//	lifecycle._quality_cache_hook_present    (3256)  ssQualityCacheHookPresent
//	sessionstart_runner._quality_cache_self_heal      ssQualitySelfHeal
//
// measure.__file__ is <plugin root>/skills/token-optimizer/scripts/measure.py;
// Path.resolve() of it is ptResolveExisting (GetFinalPathNameByHandle, the
// spelling CPython returns). Where the resolve cannot be reproduced the hook
// hands off.

import (
	"errors"
	"path/filepath"
	"strings"
)

// ssMeasurePy is str(Path(measure.__file__).resolve()).
func ssMeasurePy(c *ssCtx) string {
	p, ok := ptResolveExisting(filepath.Join(c.plan.root, "skills", "token-optimizer", "scripts", "measure.py"))
	if !ok {
		ptQFail("measure_py_resolve")
	}
	return p
}

// ssMeasurePySlashed is the resolved measure.py with "\" turned into "/"
// (the os.name == "nt" branch of both plugin-tree probes).
func ssMeasurePySlashed(c *ssCtx) string {
	return strings.ReplaceAll(ssMeasurePy(c), `\`, "/")
}

// ssIsRunningFromPluginCache is _is_running_from_plugin_cache.
func ssIsRunningFromPluginCache(c *ssCtx) bool {
	return strings.Contains(ssMeasurePySlashed(c), "/plugins/cache/")
}

// ssIsRunningFromSyncedPlugin is _is_running_from_synced_plugin.
func ssIsRunningFromSyncedPlugin(c *ssCtx) bool {
	return strings.Contains(ssMeasurePySlashed(c), "/plugins/synced/")
}

// ssPyRaised is an exception _is_plugin_installed lets escape; its text is
// str(e) (only callers that print it to stderr use it).
type ssPyRaised struct{ msg string }

func (e ssPyRaised) Error() string { return e.msg }

var errSsUnicodeDecode = ssPyRaised{"'utf-8' codec can't decode bytes: invalid utf-8"}

// ssPyTypeName is type(v).__name__ for a decoded JSON value.
func ssPyTypeName(v any) string {
	switch x := v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case []any:
		return "list"
	case pyObj:
		return "dict"
	case float64:
		return "float"
	default:
		if n, ok := x.(interface{ String() string }); ok && strings.ContainsAny(n.String(), ".eE") {
			return "float"
		}
		return "int"
	}
}

// ssPyLowerContains is `needle in s.lower()` for an ASCII needle. Python's
// str.lower uses the full case mapping: only U+0130 lowers to two code
// points there, which can break (or not make) an ASCII match Go's simple
// mapping would see.
func ssPyLowerContains(s, needle string) bool {
	if ptQASCII(s) {
		return strings.Contains(strings.ToLower(s), needle)
	}
	if strings.ContainsRune(s, 0x130) {
		ptQFail("str_lower_dotted_capital_i")
	}
	return strings.Contains(strings.ToLower(s), needle)
}

// ssPluginInstalled is _is_plugin_installed: (installed, the exception it
// raises). json.JSONDecodeError and OSError are caught there; a
// UnicodeDecodeError, an AttributeError (data or a key that is not a dict /
// str) and a TypeError (a "plugins" value that is not iterable) escape.
func ssPluginInstalled(c *ssCtx) (bool, error) {
	registry := filepath.Join(c.env.claudeDir, "plugins", "installed_plugins.json")
	if ptQExists(registry) {
		f := ptQReadJSON(registry, false)
		switch f.state {
		case ptQFileBadUTF8:
			return false, errSsUnicodeDecode
		case ptQFileOK:
			d, ok := f.v.(pyObj)
			if !ok {
				return false, ssPyRaised{"'" + ssPyTypeName(f.v) + "' object has no attribute 'get'"}
			}
			switch p := ptQGet(d, "plugins", pyObj{}).(type) {
			case pyObj:
				for _, kv := range p {
					if ssPyLowerContains(kv.k, "token-optimizer") {
						return true, nil
					}
				}
			case []any:
				for _, k := range p {
					s, ok := k.(string)
					if !ok {
						return false, ssPyRaised{"'" + ssPyTypeName(k) + "' object has no attribute 'lower'"}
					}
					if ssPyLowerContains(s, "token-optimizer") {
						return true, nil
					}
				}
			case string:
				// iterating a str yields single characters: never a match
			default:
				return false, ssPyRaised{"'" + ssPyTypeName(p) + "' object is not iterable"}
			}
		}
		// missing / not a regular file / OSError / JSONDecodeError: caught
	}
	return ssIsRunningFromSyncedPlugin(c), nil
}

// ssIsPluginInstalled is _is_plugin_installed for a caller that does not
// catch what it raises (the hook hands off where Python would crash).
func ssIsPluginInstalled(c *ssCtx) bool {
	ok, err := ssPluginInstalled(c)
	if err != nil {
		ptQFail("is_plugin_installed_raises")
	}
	return ok
}

// ssQualityCacheMarkers is measure._QUALITY_CACHE_HOOK_MARKERS.
var ssQualityCacheMarkers = [...]string{"quality-cache", "userpromptsubmit_runner.py"}

var errSsNotIterable = errors.New("object is not iterable")

// ssStrHasMarker is _command_drives_quality_cache(str(v)). A marker is made
// of letters, "-", "_" and "." only, so it occurs in the repr of a JSON value
// exactly when it occurs in one of the strings (keys or values) inside it:
// quotes, separators and escapes cannot join two pieces into one marker, and
// None/True/numbers never spell one.
func ssStrHasMarker(v any) bool {
	switch x := v.(type) {
	case string:
		for _, m := range ssQualityCacheMarkers {
			if strings.Contains(x, m) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if ssStrHasMarker(e) {
				return true
			}
		}
	case pyObj:
		for _, kv := range x {
			if ssStrHasMarker(kv.k) || ssStrHasMarker(kv.v) {
				return true
			}
		}
	}
	return false
}

// ssQualityCacheHookPresent is _quality_cache_hook_present(groups): any group
// in (groups or []) whose str() carries a marker. Iterating a dict yields its
// keys, a str its single characters (never a marker); a truthy number or
// True raises TypeError (the error).
func ssQualityCacheHookPresent(groups any) (bool, error) {
	if !ptQTruthy(groups) {
		return false, nil
	}
	switch g := groups.(type) {
	case []any:
		for _, e := range g {
			if ssStrHasMarker(e) {
				return true, nil
			}
		}
		return false, nil
	case pyObj:
		for _, kv := range g {
			if ssStrHasMarker(kv.k) {
				return true, nil
			}
		}
		return false, nil
	case string:
		return false, nil
	}
	return false, errSsNotIterable
}

// ssQualitySelfHeal is sessionstart_runner._quality_cache_self_heal: a no-op
// for a plugin install (and wherever Python's blanket except fires); a script
// install whose settings.json lacks the quality-cache hook runs
// setup_quality_bar(quiet=True), which is not ported: that hands off.
func ssQualitySelfHeal(c *ssCtx) {
	if ssIsRunningFromPluginCache(c) {
		return
	}
	installed, err := ssPluginInstalled(c)
	if err != nil || installed {
		return
	}
	if cfgPath := c.env.configPath(); ptQExists(cfgPath) {
		f := ptQReadJSON(cfgPath, false)
		if f.state != ptQFileOK {
			return // read_text / json.loads raised: swallowed
		}
		d, ok := f.v.(pyObj)
		if !ok {
			return // .get on a non-dict: AttributeError, swallowed
		}
		if ptQTruthy(ptQGet(d, "quality_bar_disabled", false)) {
			return
		}
	}
	settings := filepath.Join(c.env.claudeDir, "settings.json")
	if !ptQExists(settings) {
		return
	}
	f := ptQReadJSON(settings, false)
	if f.state != ptQFileOK {
		return
	}
	d, ok := f.v.(pyObj)
	if !ok {
		return
	}
	hooks, ok := ptQGet(d, "hooks", pyObj{}).(pyObj)
	if !ok {
		return
	}
	present, err := ssQualityCacheHookPresent(ptQGet(hooks, "UserPromptSubmit", []any{}))
	if err != nil || present {
		return
	}
	ptQFail("quality_selfheal_setup_quality_bar")
}
