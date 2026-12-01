package main

import (
	"path/filepath"
	"testing"
)

func TestPtQualitySelfHeal(t *testing.T) {
	root := t.TempDir()
	ptQWrite(t, filepath.Join(root, "skills", "token-optimizer", "scripts", "measure.py"), "#")
	snap := t.TempDir()
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_SNAPSHOT_DIR": snap})
	noop := func() bool {
		_, ok := ptQTry(func() bool { e.selfHealIsNoop(root); return true })
		return ok
	}
	if !noop() {
		t.Error("no config.json: no-op")
	}
	ptQWrite(t, filepath.Join(snap, "config", "config.json"), `{}`)
	if !noop() {
		t.Error("no settings.json: no-op")
	}
	ptQWrite(t, filepath.Join(e.claudeDir, "settings.json"), `{"hooks": {}}`)
	if noop() {
		t.Error("script install with config and settings: setup_quality_bar runs, must hand off")
	}
	ptQWrite(t, filepath.Join(e.claudeDir, "plugins", "installed_plugins.json"), `{"plugins": {"token-optimizer@x": []}}`)
	if !noop() {
		t.Error("registered plugin: no-op")
	}
	cache := filepath.Join(t.TempDir(), "plugins", "cache", "p")
	ptQWrite(t, filepath.Join(cache, "skills", "token-optimizer", "scripts", "measure.py"), "#")
	ptQWrite(t, filepath.Join(e.claudeDir, "plugins", "installed_plugins.json"), `{}`)
	if _, ok := ptQTry(func() bool { e.selfHealIsNoop(cache); return true }); !ok {
		t.Error("running from the plugin cache: no-op")
	}
	ptQWrite(t, filepath.Join(snap, "config", "config.json"), `{"quality_bar_disabled": true}`)
	if !noop() {
		t.Error("quality bar disabled: no-op")
	}
}
