package main

// pt_quality_flags.go: lifecycle._is_v5_feature_enabled (lifecycle.py 3654)
// and _read_config_flag (lifecycle.py 3430) for the quality tick's v5
// features, with plugin_env.interpret_flag_value and config_cache.read.
// project_config_value only reads inside a Claude Code cloud VM; this port
// runs on local hosts only, where it is always None.

import (
	"path/filepath"
	"strings"
)

type ptQFeature struct{ envVar, configKey string }

// The V5_FEATURES entries the quality tick reads (all default True, none
// tri-state).
var ptQFeatures = map[string]ptQFeature{
	"quality_nudges":        {"TOKEN_OPTIMIZER_QUALITY_NUDGES", "v5_quality_nudges"},
	"context_size_advisory": {"TOKEN_OPTIMIZER_CONTEXT_ADVISORY", "v5_context_size_advisory"},
	"loop_detection":        {"TOKEN_OPTIMIZER_LOOP_DETECTION", "v5_loop_detection"},
}

// configPath is measure.CONFIG_PATH.
func (e *ptQEnv) configPath() string {
	if ov := pyStrip(e.envOr("TOKEN_OPTIMIZER_SNAPSHOT_DIR")); ov != "" {
		p, ok := ptPathOverride(ov)
		if !ok {
			ptQFail("snapshot override pathlib may resolve differently")
		}
		return filepath.Join(p, "config", "config.json")
	}
	pd, ok := ptPluginDataDir()
	if !ok {
		ptQFail("plugin data dir this port cannot resolve")
	}
	if pd != "" {
		return filepath.Join(pd, "config", "config.json")
	}
	return filepath.Join(e.claudeDir, "token-optimizer", "config.json")
}

// readConfig is config_cache.read(CONFIG_PATH): the dict, or {}.
func (e *ptQEnv) readConfig() pyObj {
	f := ptQReadJSON(e.configPath(), false)
	if f.state != ptQFileOK {
		return pyObj{}
	}
	if o, ok := f.v.(pyObj); ok {
		return o
	}
	return pyObj{}
}

// readConfigFlag is _read_config_flag(key, def) on a local host.
func (e *ptQEnv) readConfigFlag(key string, def any) any {
	if key == "pricing_tier" {
		ptQFail("pricing_tier comes through the config_cache tier snapshot")
	}
	if v, ok := pyObjGet(e.readConfig(), key); ok {
		return v
	}
	return def
}

// ptQInterpretFlag is plugin_env.interpret_flag_value (no tri-state): the
// decision, and false when it falls through.
func ptQInterpretFlag(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case nil:
		return false, false // str(None) = "None": unrecognized
	case []any, pyObj:
		return false, false // a repr is never a flag word
	}
	if n, isNum := ptQNumOf(v); isNum {
		return n.truthy(), true
	}
	s, ok := v.(string)
	if !ok {
		ptQFail("flag value of an unexpected type")
	}
	switch strings.ToLower(pyStrip(s)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off", "":
		return false, true
	}
	return false, false // no non-ASCII text lowers to one of these words
}

// featureEnabled is _is_v5_feature_enabled(name) for ptQFeatures (default
// True).
func (e *ptQEnv) featureEnabled(name string) bool {
	f, ok := ptQFeatures[name]
	if !ok {
		ptQFail("v5 feature not ported: " + name)
	}
	if v, set := e.resolveFeatureEnv(f.envVar); set {
		if r, decisive := ptQInterpretFlag(v); decisive {
			return r
		}
	}
	if v := e.readConfigFlag(f.configKey, nil); v != nil {
		if r, decisive := ptQInterpretFlag(v); decisive {
			return r
		}
	}
	return true
}
