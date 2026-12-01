package main

import (
	"path/filepath"
	"testing"
)

func TestPtQualityFeatureFlags(t *testing.T) {
	snap := t.TempDir()
	cfg := filepath.Join(snap, "config", "config.json")
	for _, c := range []struct {
		env    map[string]string
		config string
		want   bool
	}{
		{map[string]string{}, "", true},
		{map[string]string{"TOKEN_OPTIMIZER_QUALITY_NUDGES": "off"}, `{"v5_quality_nudges": true}`, false},
		{map[string]string{"TOKEN_OPTIMIZER_QUALITY_NUDGES": "maybe"}, `{"v5_quality_nudges": false}`, false},
		{map[string]string{}, `{"v5_quality_nudges": 0}`, false},
		{map[string]string{}, `{"v5_quality_nudges": "YES"}`, true},
		{map[string]string{}, `{"v5_quality_nudges": "later"}`, true},
		{map[string]string{}, `[1]`, true},
	} {
		c.env["TOKEN_OPTIMIZER_SNAPSHOT_DIR"] = snap
		e := newPtQTestEnv(t, c.env)
		ptQWrite(t, cfg, c.config)
		got, ok := ptQTry(func() bool { return e.featureEnabled("quality_nudges") })
		if !ok || got != c.want {
			t.Errorf("env %v config %s: %v %v, want %v", c.env, c.config, got, ok, c.want)
		}
	}
}
