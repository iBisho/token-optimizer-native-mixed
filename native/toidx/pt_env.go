package main

// pt_env.go: where the PostToolUse handlers keep their data
// (plugin_env.resolve_snapshot_dir, runtime_env.claude_home / remote_host),
// for the configurations this port resolves with certainty. ok=false means
// "Python might resolve this differently": the call is handed to Python.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ptHome is runtime_env._safe_home() when Path.home() works.
func ptHome() (string, bool) {
	h := pyHome()
	if h == "" || !filepath.IsAbs(h) {
		return "", false
	}
	return filepath.Clean(h), true
}

// ptClaudeHome is runtime_env.claude_home().
func ptClaudeHome() (string, bool) {
	dir, ok := claudeConfigDir()
	if !ok {
		return "", false
	}
	if dir != "" {
		return dir, true
	}
	h, ok := ptHome()
	if !ok {
		return "", false
	}
	return filepath.Join(h, ".claude"), true
}

// ptLocalHost: runtime_env.remote_host() is "" (not a cloud or Cowork VM) and
// no hosted-VM marker is set at all. Anything else goes to Python.
func ptLocalHost() bool {
	for _, k := range []string{"CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE", "TOKEN_OPTIMIZER_CLOUD_KIT_VERSION",
		"CLAUDE_CODE_REMOTE_SESSION_ID", "CLAUDE_CODE_CONTAINER_ID"} {
		if pyStrip(os.Getenv(k)) != "" {
			return false
		}
	}
	switch strings.ToLower(pyStrip(os.Getenv("TOKEN_OPTIMIZER_REMOTE_HOST"))) {
	case "", "local", "none", "off":
	default:
		return false
	}
	for _, k := range []string{"CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA"} {
		if strings.Contains(strings.ReplaceAll(os.Getenv(k), `\`, "/"), "/plugins/synced/") {
			return false
		}
	}
	switch strings.ToLower(pyStrip(os.Getenv("CLAUDE_CODE_REMOTE"))) {
	case "1", "true", "yes", "on":
		return false
	}
	return true
}

// ptPathOverride is Path(value).expanduser() for a value this port maps
// exactly: absolute, no "~", no ".." (Path keeps those, Clean would drop them).
func ptPathOverride(v string) (string, bool) {
	if strings.HasPrefix(v, "~") || !filepath.IsAbs(v) {
		return "", false
	}
	for _, part := range pathParts(v) {
		if part == ".." {
			return "", false
		}
	}
	if strings.HasPrefix(v, `\\`) || strings.HasPrefix(v, "//") {
		return "", false
	}
	return filepath.Clean(v), true
}

// ptRegisteredPluginDataDirs is plugin_env._registered_plugin_data_dirs.
func ptRegisteredPluginDataDirs(home string) ([]string, bool) {
	base := filepath.Join(home, "plugins", "data")
	registry := filepath.Join(home, "plugins", "installed_plugins.json")
	if !isFileFollow(registry) {
		return nil, true
	}
	st, err := os.Stat(registry)
	if err != nil {
		return nil, false
	}
	if st.Size() > 1_048_576 {
		return nil, true
	}
	reg, ok := loadJSONObject(registry, 1_048_576)
	if !ok {
		return nil, false // not a dict, or JSON Go cannot judge: let Python decide
	}
	plugins := map[string]any{}
	if pv, present := reg["plugins"]; present {
		m, ok := pv.(map[string]any)
		if !ok {
			return nil, true
		}
		plugins = m
	}
	seen := map[string]bool{}
	var out []string
	for key := range plugins {
		if !strings.HasPrefix(key, "token-optimizer@") {
			continue
		}
		mkt := key[len("token-optimizer@"):]
		if !safeMarketplaceName.MatchString(mkt) {
			continue
		}
		cand := filepath.Join(base, "token-optimizer-"+mkt)
		if isSafeSubdir(cand, base) && !seen[cand] {
			seen[cand] = true
			out = append(out, cand)
		}
	}
	sort.Slice(out, func(i, j int) bool { return filepath.Base(out[i]) < filepath.Base(out[j]) })
	return out, true
}

// ptPluginDataDir is plugin_env.resolve_plugin_data_dir() ("" = None).
func ptPluginDataDir() (string, bool) {
	home, ok := ptClaudeHome()
	if !ok {
		return "", false
	}
	base := filepath.Join(home, "plugins", "data")
	if v := os.Getenv("TOKEN_OPTIMIZER_PLUGIN_DATA"); v != "" {
		res, changed := resolvePlain(v)
		if changed {
			return "", false
		}
		if isSafeSubdir(res, base) {
			return res, true
		}
	}
	if os.Getenv("CLAUDE_PLUGIN_DATA") != "" {
		userHome, ok := ptHome()
		if !ok {
			return "", false
		}
		id, ok := claudePluginDataIdentity(userHome)
		if !ok {
			return "", false
		}
		if id != "" {
			return id, true
		}
	}
	cands, ok := ptRegisteredPluginDataDirs(home)
	if !ok {
		return "", false
	}
	if len(cands) == 0 && isDirFollow(base) {
		matches, err := filepath.Glob(filepath.Join(base, "token-optimizer-*"))
		if err != nil {
			return "", false
		}
		for _, m := range matches {
			if isSafeSubdir(m, base) {
				cands = append(cands, m)
			}
		}
		sort.Slice(cands, func(i, j int) bool { return filepath.Base(cands[i]) < filepath.Base(cands[j]) })
	}
	if len(cands) == 0 {
		return "", true
	}
	return cands[0], true
}

// ptSnapshotDir is plugin_env.resolve_snapshot_dir().
func ptSnapshotDir() (string, bool) {
	if ov := pyStrip(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")); ov != "" {
		return ptPathOverride(ov)
	}
	pd, ok := ptPluginDataDir()
	if !ok {
		return "", false
	}
	if pd != "" {
		return filepath.Join(pd, "data"), true
	}
	home, ok := ptClaudeHome()
	if !ok {
		return "", false
	}
	return filepath.Join(home, "_backups", "token-optimizer"), true
}
