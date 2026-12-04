//go:build windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newSsSetCtx: temp CLAUDE_DIR, snapshot override (config + heal dir) and a
// plugin root; cache=true puts the root under plugins/cache/<mkt>/token-optimizer/<v>.
func newSsSetCtx(t *testing.T, cache bool) *ssCtx {
	t.Helper()
	snap := ssLongTempDir(t)
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	t.Setenv("CLAUDE_CONFIG_DIR", ssLongTempDir(t))
	t.Setenv("TOKEN_OPTIMIZER_REDACT_PATTERNS_FILE", "")
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_SNAPSHOT_DIR": snap})
	e.redactStatus = func() {} // no status file from a unit test
	root := filepath.Join(t.TempDir(), "src")
	if cache {
		root = filepath.Join(e.claudeDir, "plugins", "cache", "mkt", "token-optimizer", "1.0.0")
	}
	ptQWrite(t, filepath.Join(root, "skills", "token-optimizer", "scripts", "measure.py"), "#")
	ssSettingsState.snapshot = nil
	return &ssCtx{in: map[string]any{}, env: e, home: e.claudeDir, snap: snap, plan: hookPlan{root: root}}
}

// ssLongTempDir is t.TempDir() spelled the way Python's Path.resolve() spells
// it. On the CI runner TEMP is C:\Users\RUNNER~1\...: CLAUDE_CONFIG_DIR in that
// 8.3 form makes claudeConfigDir defer to Python (the resolved path differs),
// which is a correct hand-off but not what these unit tests exercise.
func ssLongTempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// ssSetWhy is the hand-off reason of the last ssSetRun that handed off.
var ssSetWhy string

func ssSetRun(c *ssCtx, f func()) bool {
	ssSetWhy = ssQTry(f)
	return ssSetWhy == ""
}

func TestSsPluginProbes(t *testing.T) {
	c := newSsSetCtx(t, true)
	if !ssIsRunningFromPluginCache(c) {
		t.Fatal("cache root not detected")
	}
	c2 := newSsSetCtx(t, false)
	if ssIsRunningFromPluginCache(c2) || ssIsPluginInstalled(c2) {
		t.Fatal("script root reported as plugin")
	}
	reg := filepath.Join(c2.env.claudeDir, "plugins", "installed_plugins.json")
	ptQWrite(t, reg, `{"plugins": {"Token-Optimizer@mkt": []}}`)
	if !ssIsPluginInstalled(c2) {
		t.Fatal("registry key not matched")
	}
	ptQWrite(t, reg, `[1]`)
	if _, err := ssPluginInstalled(c2); err == nil {
		t.Fatal("AttributeError not reported")
	}
	if ssSetRun(c2, func() { ssIsPluginInstalled(c2) }) {
		t.Fatal("raising registry should hand off")
	}
}

func TestSsQualitySelfHeal(t *testing.T) {
	c := newSsSetCtx(t, true)
	if !ssSetRun(c, func() { ssQualitySelfHeal(c) }) {
		t.Fatal("plugin install must be a no-op")
	}
	s := newSsSetCtx(t, false)
	sp := filepath.Join(s.env.claudeDir, "settings.json")
	ptQWrite(t, sp, `{"hooks": {"UserPromptSubmit": [{"hooks": [{"command": "x userpromptsubmit_runner.py"}]}]}}`)
	if !ssSetRun(s, func() { ssQualitySelfHeal(s) }) {
		t.Fatal("present hook must be a no-op")
	}
	ptQWrite(t, sp, `{"hooks": {}}`)
	if ssSetRun(s, func() { ssQualitySelfHeal(s) }) {
		t.Fatal("missing hook must hand off to setup_quality_bar")
	}
	ptQWrite(t, sp, `{"hooks": []}`)
	if !ssSetRun(s, func() { ssQualitySelfHeal(s) }) {
		t.Fatal("AttributeError is swallowed")
	}
}

func TestSsSettingsSelfHealSnapshot(t *testing.T) {
	c := newSsSetCtx(t, true)
	sp := filepath.Join(c.env.claudeDir, "settings.json")
	ptQWrite(t, sp, `{"model": "opus", "env": {"A": "b"}, "apiToken": "zzz", "hooks": {}}`)
	if !ssSetRun(c, func() { ssEHSelfHeal(c) }) {
		t.Fatalf("healthy sighting handed off: %s", ssSetWhy)
	}
	heal := ssHealDir(c)
	hw, err := os.ReadFile(filepath.Join(heal, "highwater.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(hw) != "{\r\n  \"model\": \"opus\",\r\n  \"hooks\": {}\r\n}\r\n" {
		t.Fatalf("highwater = %q", hw)
	}
	meta, _ := os.ReadFile(filepath.Join(heal, "highwater.meta.json"))
	if !strings.Contains(string(meta), "\"withheld_keys\": [\r\n    \"apiToken\",\r\n    \"env\"\r\n  ]") {
		t.Fatalf("meta = %q", meta)
	}
	lh, _ := os.ReadFile(filepath.Join(heal, "last_healthy.json"))
	if !strings.HasSuffix(string(lh), "\"key_count\": 4}\r\n") {
		t.Fatalf("last_healthy = %q", lh)
	}
	log1, _ := os.ReadFile(filepath.Join(heal, "heal_log.jsonl"))
	if strings.Count(string(log1), "\"snapshot\"") != 1 {
		t.Fatalf("heal log = %q", log1)
	}
	// Same file again: no new snapshot.
	if !ssSetRun(c, func() { ssEHSelfHeal(c) }) {
		t.Fatal("second sighting handed off")
	}
	log2, _ := os.ReadFile(filepath.Join(heal, "heal_log.jsonl"))
	if string(log2) != string(log1) {
		t.Fatalf("unchanged settings re-snapshotted: %q", log2)
	}
	// A wipe that the snapshot can repair hands off (the restore).
	ptQWrite(t, sp, `{"hooks": {}}`)
	if ssSetRun(c, func() { ssEHSelfHeal(c) }) {
		t.Fatal("restore must hand off")
	}
}

func TestSsEHSettingsCleanupPeriod(t *testing.T) {
	c := newSsSetCtx(t, true)
	sp := filepath.Join(c.env.claudeDir, "settings.json")
	ptQWrite(t, sp, "{\n  \"model\": \"é\"\n}\n")
	if !ssSetRun(c, func() { ssEHCleanupPeriod(c) }) {
		t.Fatal("handed off")
	}
	b, _ := os.ReadFile(sp)
	if string(b) != "{\n  \"model\": \"é\",\n  \"cleanupPeriodDays\": 99999\n}\n" {
		t.Fatalf("settings = %q", b)
	}
	if !strings.Contains(c.err.String(), "Set cleanupPeriodDays=99999") {
		t.Fatalf("stderr = %q", c.err.String())
	}
	c.err.Reset()
	ssEHCleanupPeriod(c)
	if c.err.Len() != 0 {
		t.Fatal("second run wrote again")
	}
}

func TestSsHookIdentity(t *testing.T) {
	for cmd, want := range map[string]string{
		"python3 measure.py quality-cache --warn --quiet":                               "measure.py:quality-cache",
		"python3 read_cache.py --quiet":                                                 "read_cache.py",
		"python3 read_cache.py --clear --quiet":                                         "read_cache.py:--clear",
		"echo COMPACTION GUIDANCE here":                                                 "echo:COMPACTION",
		`python3 "C:\x\measure.py" compact-restore --new-session-only`:                  "measure.py:compact-restore:--new-session-only",
		`D="$(ls -d /a/*/ | sort -V | tail -n1)"; python3 "$D/run.py" x.py session-end`: "x.py:session-end",
		"bash -c `which python3` foo.py --clear":                                        "foo.py:foo.py:--clear", // the script after the subshell counts as the subcommand
	} {
		if got := ssHookCommandIdentity(cmd); got != want {
			t.Errorf("%q: got %q want %q", cmd, got, want)
		}
	}
}

func TestSsEHQualityBar(t *testing.T) {
	s := newSsSetCtx(t, false)
	sp := filepath.Join(s.env.claudeDir, "settings.json")
	ptQWrite(t, sp, `{"statusLine": {"command": "node /h/token-optimizer/scripts/statusline.js"},`+
		` "hooks": {"UserPromptSubmit": [{"hooks": [{"command": "measure.py quality-cache"}]}]}}`)
	if !ssSetRun(s, func() { ssEHQualityBar(s) }) {
		t.Fatal("installed quality bar handed off")
	}
	ptQWrite(t, sp, `{"hooks": {}}`)
	if ssSetRun(s, func() { ssEHQualityBar(s) }) {
		t.Fatal("missing statusLine must hand off")
	}
	c := newSsSetCtx(t, true)
	ptQWrite(t, filepath.Join(c.env.claudeDir, "settings.json"), `{"statusLine": {"command": "mine"}}`)
	if !ssSetRun(c, func() { ssEHQualityBar(c) }) {
		t.Fatal("plugin with a statusLine handed off")
	}
}

func TestSsFixMalformedHooks(t *testing.T) {
	c := newSsSetCtx(t, true)
	sp := filepath.Join(c.env.claudeDir, "settings.json")
	ptQWrite(t, sp, `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "echo $(date)"}]}]}}`)
	if ssSetRun(c, func() { ssFixMalformedHookCommands(c) }) {
		t.Fatal("unseeded ledger must hand off")
	}
	dest, _ := ptResolveExisting(sp)
	key := strings.ReplaceAll(strings.ToLower(dest), "/", `\`)
	led, _ := json.Marshal(map[string]any{"version": 1, "files": map[string]any{}, "seeded": map[string]any{},
		"reported": map[string]any{}, "contexts": map[string]any{}, "contexts_seeded": map[string]any{key: 1}})
	ptQWrite(t, filepath.Join(ssHealDir(c), "hook_provenance.json"), string(led))
	n, ok := ptQTry(func() int { return ssFixMalformedHookCommands(c) })
	if !ok || n != 0 {
		t.Fatal("seeded ledger, unproven foreign hook: expected a native 0")
	}
	ptQWrite(t, sp, `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "python $(x)/measure.py"}]}]}}`)
	if ssSetRun(c, func() { ssFixMalformedHookCommands(c) }) {
		t.Fatal("first report of an unproven command of ours must hand off")
	}
}

func TestSsPyEqual(t *testing.T) {
	a, _ := pyJSONLoads(`{"a": [1, 2.0, true], "b": {"x": null}}`)
	b, _ := pyJSONLoads(`{"b": {"x": null}, "a": [1.0, 2, 1]}`)
	if !ssPyEqual(a, b) {
		t.Fatal("expected equal")
	}
	c, _ := pyJSONLoads(`{"a": [1, 2.5, true], "b": {"x": null}}`)
	if ssPyEqual(a, c) {
		t.Fatal("expected different")
	}
}
