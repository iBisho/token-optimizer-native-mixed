package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newPtQTestEnv is a sandboxed ptQEnv: only the given variables, an empty
// Claude home, a cwd without .claude, trends.db under <tmp>/snap.
func newPtQTestEnv(t *testing.T, vars map[string]string) *ptQEnv {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{"claude/token-optimizer", "cwd", "snap"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &ptQEnv{
		lookup:    func(k string) (string, bool) { v, ok := vars[k]; return v, ok },
		claudeDir: filepath.Join(dir, "claude"),
		cacheDir:  filepath.Join(dir, "claude", "token-optimizer"),
		trendsDB:  func() (string, bool) { return filepath.Join(dir, "snap", "trends.db"), true },
		cwd:       filepath.Join(dir, "cwd"),
		now:       time.UnixMilli(1_800_000_000_000),
	}
}

func ptQWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ptQTry runs f and reports a hand-off instead of panicking.
func ptQTry[T any](f func() T) (v T, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(ptQUnsure); !is {
				panic(r)
			}
			ok = false
		}
	}()
	return f(), true
}

// tests/test_effective_compact_window.py MODEL_WINDOWS.
func TestPtQualityModelWindowsTable(t *testing.T) {
	for model, want := range map[string]int64{
		"claude-haiku-5-5": 1_000_000, "claude-haiku-5-5-20261001": 1_000_000, "claude-haiku-4-5": 200_000,
		"claude-haiku-4-5-20251001": 200_000, "claude-3-haiku": 200_000, "claude-sonnet-4-6": 200_000,
		"claude-sonnet-4-6-20250929": 200_000, "claude-sonnet-4-6[1m]": 1_000_000, "sonnet[1m]": 1_000_000,
		"claude-sonnet-5": 1_000_000, "claude-sonnet-5-5": 1_000_000, "sonnet": 1_000_000,
		"claude-opus-4-6": 200_000, "claude-opus-4-6[1m]": 1_000_000, "claude-opus-4-7": 1_000_000,
		"claude-opus-4-8": 1_000_000, "claude-opus-5": 1_000_000, "claude-opus-5-5": 1_000_000, "opus": 1_000_000,
		"claude-fable-5": 1_000_000, "claude-fable-5-1": 1_000_000, "fable": 1_000_000,
		"claude-mythos-5-1": 1_000_000, "haiku": 200_000,
		// provider prefixes and legacy ids
		"us.anthropic.claude-haiku-4-5": 200_000, "bedrock:claude-opus-4-6": 200_000,
		"anthropic/claude-sonnet-5": 1_000_000, "claude-3-5-sonnet-20241022": 200_000, "claude-2": 200_000,
		"claude-instant-1": 200_000, "my-gateway-alias": 1_000_000, "": 200_000,
	} {
		if got := ptClaudeModelWindow(model); got != want {
			t.Errorf("_claude_model_window(%q) = %d, want %d", model, got, want)
		}
	}
}

func TestPtQualityStripProviderPrefixes(t *testing.T) {
	for in, want := range map[string]string{
		"us.anthropic.claude-haiku-4-5": "claude-haiku-4-5", "global.anthropic.claude-sonnet-4-5": "claude-sonnet-4-5",
		"claude-3.5-sonnet": "claude-3.5-sonnet", "bedrock:claude-x": "claude-x", "foo:claude-x": "foo:claude-x",
		"openrouter/anthropic/claude-opus-5": "claude-opus-5", "x/123": "x/123", " Claude-Opus-5 ": "claude-opus-5",
	} {
		if got := ptStripProviderPrefixes(in); got != want {
			t.Errorf("_strip_provider_prefixes(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPtQualityContextSizeOverride(t *testing.T) {
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "200000"})
	for _, m := range []string{"claude-sonnet-5", "claude-haiku-5-5"} {
		if got := e.contextWindowForModelStr(&m); got == nil || *got != 200_000 {
			t.Errorf("%s: %v", m, got)
		}
	}
	if got := e.contextWindowForModelStr(nil); got == nil || *got != 200_000 {
		t.Errorf("None with an override: %v", got)
	}
	e = newPtQTestEnv(t, nil)
	if got := e.contextWindowForModelStr(nil); got != nil {
		t.Errorf("None without an override: %v", *got)
	}
}

// tests/test_context_window_disclosure.py and test_tool_call_thresholds_lazy.py.
func TestPtQualityDetectContextWindow(t *testing.T) {
	cases := []struct {
		vars     map[string]string
		settings string
		size     int64
		source   string
	}{
		{nil, "", 1_000_000, "default (1M, Sonnet 5+/Opus 4.7+/Haiku 5.5 native. Override: TOKEN_OPTIMIZER_CONTEXT_SIZE)"},
		{map[string]string{"CLAUDE_CODE_DISABLE_1M_CONTEXT": "1"}, "", 200_000, "env: CLAUDE_CODE_DISABLE_1M_CONTEXT"},
		{map[string]string{"CLAUDE_CODE_DISABLE_1M_CONTEXT": " Yes "}, "", 200_000, "env: CLAUDE_CODE_DISABLE_1M_CONTEXT"},
		{map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "350000"}, "", 350_000, "env: TOKEN_OPTIMIZER_CONTEXT_SIZE"},
		{map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "0"}, "", 1_000_000, "default (1M, Sonnet 5+/Opus 4.7+/Haiku 5.5 native. Override: TOKEN_OPTIMIZER_CONTEXT_SIZE)"},
		{map[string]string{"CLAUDE_MODEL": "Claude-Sonnet-4-6"}, "", 200_000, "model: claude-sonnet-4-6 (200K)"},
		{nil, `{"model": "opus"}`, 1_000_000, "settings: opus (1M)"},
		{nil, `{"env": {"CLAUDE_CODE_DISABLE_1M_CONTEXT": true}}`, 200_000, "env: CLAUDE_CODE_DISABLE_1M_CONTEXT"},
		{nil, `{"env": {"TOKEN_OPTIMIZER_CONTEXT_SIZE": 400000}}`, 400_000, "env: TOKEN_OPTIMIZER_CONTEXT_SIZE"},
		{nil, `{"model": 5`, 1_000_000, "default (1M, Sonnet 5+/Opus 4.7+/Haiku 5.5 native. Override: TOKEN_OPTIMIZER_CONTEXT_SIZE)"},
	}
	for i, c := range cases {
		e := newPtQTestEnv(t, c.vars)
		if c.settings != "" {
			ptQWrite(t, filepath.Join(e.claudeDir, "settings.json"), c.settings)
		}
		size, src := e.detectContextWindow()
		if size != c.size || src != c.source {
			t.Errorf("case %d: (%d, %q), want (%d, %q)", i, size, src, c.size, c.source)
		}
	}
	// What Python cannot do quietly hands off.
	for i, c := range []struct {
		vars     map[string]string
		settings string
	}{
		{map[string]string{"CLAUDE_MODEL": "claude-3-haiku"}, ""}, // stderr warning
		{nil, `{"model": 5}`},                             // .lower() on an int raises
		{nil, `[1, 2]`},                                   // .get on a list raises
		{nil, "{\"model\": \"\xff\"}"},                    // UnicodeDecodeError escapes
		{map[string]string{"CLAUDE_MODEL": "clаude"}, ""}, // non-ASCII lower()
	} {
		e := newPtQTestEnv(t, c.vars)
		if c.settings != "" {
			ptQWrite(t, filepath.Join(e.claudeDir, "settings.json"), c.settings)
		}
		if _, ok := ptQTry(func() int64 { s, _ := e.detectContextWindow(); return s }); ok {
			t.Errorf("hand-off case %d resolved", i)
		}
	}
}

func ptQResolve(t *testing.T, vars map[string]string, settings, model string) ptQCompactWindow {
	t.Helper()
	e := newPtQTestEnv(t, vars)
	if settings != "" {
		ptQWrite(t, filepath.Join(e.claudeDir, "settings.json"), settings)
	}
	m := &model
	if model == "" {
		m = nil
	}
	r, ok := ptQTry(func() ptQCompactWindow { return e.resolveCompactWindow(m) })
	if !ok {
		t.Fatalf("resolveCompactWindow(%q) handed off", model)
	}
	return r
}

// tests/test_effective_compact_window.py.
func TestPtQualityEffectiveCompactWindow(t *testing.T) {
	ms := `{"autoCompactWindow": 300000, "modelSettings": {"claude-sonnet-5": {"autoCompactWindow": 400000}}}`
	cases := []struct {
		name     string
		vars     map[string]string
		settings string
		model    string
		tokens   int64
		source   string
		override bool
	}{
		{"default 1M", nil, "", "claude-sonnet-5", 967_000, "default (~967K for 1M-native models)", false},
		{"default 200K", nil, "", "claude-sonnet-4-6", 200_000, "default (model window 200000)", false},
		{"no model", nil, "", "", 967_000, "default (~967K for 1M-native models)", false},
		{"env beats settings", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "500000"}, ms, "claude-sonnet-5",
			500_000, "env CLAUDE_CODE_AUTO_COMPACT_WINDOW=500000", true},
		{"per-model beats top", nil, ms, "claude-sonnet-5", 400_000, "modelSettings[claude-sonnet-5].autoCompactWindow=400000", true},
		{"top level", nil, `{"autoCompactWindow": 300000}`, "claude-sonnet-5", 300_000, "autoCompactWindow=300000", true},
		{"auto", nil, `{"modelSettings": {"claude-sonnet-5": {"autoCompactWindow": "auto"}}}`, "claude-sonnet-5", 967_000,
			"modelSettings[claude-sonnet-5].autoCompactWindow='auto' (tuned default, top-level autoCompactWindow not used); default (~967K for 1M-native models)", false},
		{"1m suffix", nil, `{"modelSettings": {"claude-opus-5-5": {"autoCompactWindow": 400000}}}`, "claude-opus-5-5[1m]", 400_000,
			"modelSettings[claude-opus-5-5].autoCompactWindow=400000", true},
		{"date suffix", nil, `{"modelSettings": {"claude-opus-5-5": {"autoCompactWindow": 400000}}}`, "claude-opus-5-5-20261001", 400_000,
			"modelSettings[claude-opus-5-5].autoCompactWindow=400000", true},
		{"real shape", nil, `{"modelSettings": {"claude-opus-5-5": {"effortLevel": "medium", "autoCompactWindow": 450000}, "claude-sonnet-5-5": {"effortLevel": "high"}}}`,
			"claude-sonnet-5-5", 967_000, "default (~967K for 1M-native models)", false},
		{"clamped low", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "5000"}, "", "claude-sonnet-5", 100_000,
			"env CLAUDE_CODE_AUTO_COMPACT_WINDOW=5000 (read as 5000, floored to 100000)", true},
		{"clamped high", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "5000000"}, "", "claude-sonnet-5", 1_000_000,
			"env CLAUDE_CODE_AUTO_COMPACT_WINDOW=5000000 (read as 5000000, capped at 1000000)", true},
		{"capped at model", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "500000"}, "", "claude-sonnet-4-6", 200_000,
			"env CLAUDE_CODE_AUTO_COMPACT_WINDOW=500000; capped at model window 200000", true},
		{"pct", map[string]string{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "70"}, "", "claude-sonnet-5", 676_900,
			"default (~967K for 1M-native models) x CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=70%", true},
		{"pct on explicit", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "400000", "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "50"}, "",
			"claude-sonnet-5", 200_000, "env CLAUDE_CODE_AUTO_COMPACT_WINDOW=400000 x CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=50%", true},
		{"pct 50.5", map[string]string{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "50.5"}, "", "claude-opus-5-5", 488_335,
			"default (~967K for 1M-native models) x CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=50.5%", true},
		{"pct 12.5", map[string]string{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "12.5"}, "", "claude-opus-5-5", 120_875,
			"default (~967K for 1M-native models) x CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=12.5%", true},
		{"pct 50%", map[string]string{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "50%"}, "", "claude-opus-5-5", 483_500,
			"default (~967K for 1M-native models) x CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=50%", true},
		{"invalid env falls through", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "garbage"}, `{"autoCompactWindow": 300000}`,
			"claude-opus-5-5", 300_000, "autoCompactWindow=300000", true},
		{"auto beats top", nil, `{"autoCompactWindow": 300000, "modelSettings": {"claude-opus-5-5": {"autoCompactWindow": "auto"}}}`,
			"claude-opus-5-5", 967_000, "modelSettings[claude-opus-5-5].autoCompactWindow='auto' (tuned default, top-level autoCompactWindow not used); default (~967K for 1M-native models)", false},
		{"auto does not leak", nil, `{"autoCompactWindow": 300000, "modelSettings": {"claude-opus-5-5": {"autoCompactWindow": "auto"}}}`,
			"claude-sonnet-5-5", 300_000, "autoCompactWindow=300000", true},
		{"env beats auto", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "400000"}, `{"modelSettings": {"claude-opus-5-5": {"autoCompactWindow": "auto"}}}`,
			"claude-opus-5-5", 400_000, "env CLAUDE_CODE_AUTO_COMPACT_WINDOW=400000", true},
		{"garbage per-model", nil, `{"autoCompactWindow": 300000, "modelSettings": {"claude-opus-5-5": {"autoCompactWindow": "banana"}}}`,
			"claude-opus-5-5", 300_000, "modelSettings[claude-opus-5-5].autoCompactWindow='banana' (not a window, ignored); autoCompactWindow=300000", true},
		{"exact beats alias", nil, `{"modelSettings": {"haiku": {"autoCompactWindow": 250000}, "claude-haiku-5-5": {"autoCompactWindow": 400000}}}`,
			"claude-haiku-5-5", 400_000, "modelSettings[claude-haiku-5-5].autoCompactWindow=400000", true},
		{"exact beats alias reversed", nil, `{"modelSettings": {"claude-haiku-5-5": {"autoCompactWindow": 400000}, "haiku": {"autoCompactWindow": 250000}}}`,
			"claude-haiku-5-5", 400_000, "modelSettings[claude-haiku-5-5].autoCompactWindow=400000", true},
		{"canonical key", nil, `{"modelSettings": {"haiku": {"autoCompactWindow": 250000}, "claude-haiku-5-5-20251001": {"autoCompactWindow": 400000}}}`,
			"claude-haiku-5-5", 400_000, "modelSettings[claude-haiku-5-5-20251001].autoCompactWindow=400000", true},
		{"alias", nil, `{"modelSettings": {"haiku": {"autoCompactWindow": 250000}}}`,
			"claude-haiku-5-5", 250_000, "modelSettings[haiku].autoCompactWindow=250000", true},
		{"exact auto beats alias number", nil, `{"autoCompactWindow": 300000, "modelSettings": {"haiku": {"autoCompactWindow": 250000}, "claude-haiku-5-5": {"autoCompactWindow": "auto"}}}`,
			"claude-haiku-5-5", 967_000, "modelSettings[claude-haiku-5-5].autoCompactWindow='auto' (tuned default, top-level autoCompactWindow not used); default (~967K for 1M-native models)", false},
		{"500k read as 500", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "500k"}, "", "claude-opus-5-5", 100_000,
			"env CLAUDE_CODE_AUTO_COMPACT_WINDOW=500k (read as 500, floored to 100000)", true},
		{"read as", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "5e5"}, "", "claude-opus-5-5", 500_000,
			"env CLAUDE_CODE_AUTO_COMPACT_WINDOW=5e5 (read as 500000)", true},
		{"settings env int", nil, `{"env": {"CLAUDE_CODE_AUTO_COMPACT_WINDOW": 400000.0}}`, "claude-opus-5-5", 400_000,
			"env CLAUDE_CODE_AUTO_COMPACT_WINDOW=400000.0 (read as 400000)", true},
		{"settings float", nil, `{"autoCompactWindow": 4e5}`, "claude-opus-5-5", 400_000, "autoCompactWindow=400000.0", true},
		{"per-model bool", nil, `{"modelSettings": {"claude-opus-5-5": {"autoCompactWindow": true}}}`, "claude-opus-5-5", 967_000,
			"modelSettings[claude-opus-5-5].autoCompactWindow=True (not a window, ignored); default (~967K for 1M-native models)", false},
		{"per-model zero", nil, `{"modelSettings": {"claude-opus-5-5": {"autoCompactWindow": -1.5}}}`, "claude-opus-5-5", 967_000,
			"modelSettings[claude-opus-5-5].autoCompactWindow=-1.5 (not a window, ignored); default (~967K for 1M-native models)", false},
		{"BOM settings", nil, "\xef\xbb\xbf{\"autoCompactWindow\": 300000}", "claude-opus-5-5", 300_000, "autoCompactWindow=300000", true},
		{"settings list", nil, "[1]", "claude-opus-5-5", 967_000, "default (~967K for 1M-native models)", false},
	}
	for _, c := range cases {
		r := ptQResolve(t, c.vars, c.settings, c.model)
		if r.tokens != c.tokens || r.source != c.source || r.userOverride != c.override {
			t.Errorf("%s: (%d, %q, %v), want (%d, %q, %v)", c.name, r.tokens, r.source, r.userOverride, c.tokens, c.source, c.override)
		}
	}
	for _, pct := range []string{"100", "150", "0", "0.5", "-5", "abc", ""} {
		r := ptQResolve(t, map[string]string{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": pct}, "", "claude-opus-5-5")
		if r.tokens != 967_000 {
			t.Errorf("pct %q: %d", pct, r.tokens)
		}
	}
}

// tests/fixtures/compact_window_env_vectors.json (the host's own parse).
func TestPtQualityCompactWindowEnvVectors(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "tests", "fixtures", "compact_window_env_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Vectors []struct {
			Raw    string `json:"raw"`
			Window *int64 `json:"window"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Vectors) < 20 {
		t.Fatalf("only %d vectors", len(doc.Vectors))
	}
	for _, v := range doc.Vectors {
		r := ptQResolve(t, map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": v.Raw}, "", "claude-opus-5-5")
		if v.Window == nil {
			if r.tokens != 967_000 || strings.Contains(r.source, "env CLAUDE_CODE_AUTO_COMPACT_WINDOW") {
				t.Errorf("%q: (%d, %q), want the default", v.Raw, r.tokens, r.source)
			}
		} else if r.tokens != *v.Window || !strings.Contains(r.source, "env CLAUDE_CODE_AUTO_COMPACT_WINDOW") {
			t.Errorf("%q: (%d, %q), want %d from env", v.Raw, r.tokens, r.source, *v.Window)
		}
	}
	// The absurd-length vector keeps the exact int in its provenance.
	huge := strings.Repeat("9", 400)
	r := ptQResolve(t, map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": huge}, "", "claude-opus-5-5")
	if r.source != "env CLAUDE_CODE_AUTO_COMPACT_WINDOW="+huge+" (read as "+huge+", capped at 1000000)" {
		t.Errorf("huge: %q", r.source)
	}
	// int(1e300) is the float's exact integer value.
	r = ptQResolve(t, map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "1e22"}, "", "claude-opus-5-5")
	if !strings.HasSuffix(r.source, "(read as 10000000000000000000000, capped at 1000000)") {
		t.Errorf("1e22: %q", r.source)
	}
}

func TestPtQualityThresholdsFollowWindow(t *testing.T) {
	for _, c := range []struct {
		vars       map[string]string
		settings   string
		crit, warn int64
	}{
		{map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "1000000"}, "", 324, 202},
		{map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "200000"}, "", 40, 25},
		{nil, `{"model": "opus"}`, 324, 202},
		{map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "100000"}, "", 40, 25},
		{map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "1000000", "TOKEN_OPTIMIZER_TOOL_CALL_WARN": " 30 "}, "", 324, 30},
	} {
		e := newPtQTestEnv(t, c.vars)
		if c.settings != "" {
			ptQWrite(t, filepath.Join(e.claudeDir, "settings.json"), c.settings)
		}
		th := e.toolCallWarnThresholds()
		if th[0].at != c.crit || th[1].at != c.warn || th[0].level != "CRITICAL" || th[1].level != "WARNING" {
			t.Errorf("%v: %+v", c.vars, th)
		}
		if want := ptQStr(c.crit) + "+ tool calls, adherence degraded"; th[0].message != want {
			t.Errorf("message %q", th[0].message)
		}
	}
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_TOOL_CALL_WARN": "lots"})
	if _, ok := ptQTry(func() []ptQThreshold { return e.toolCallWarnThresholds() }); ok {
		t.Error("an invalid _int_env value prints a warning: must hand off")
	}
}

func TestPtQualityCurveBandGrade(t *testing.T) {
	for _, c := range []struct {
		fill float64
		q    int64
	}{{0, 98}, {0.05, 97}, {0.1, 96}, {0.75, 79}, {0.95, 76}, {1, 76}, {1.5, 76}, {-1, 98}} {
		if got, name := ptEstimateQualityWithCurve(pyFl(c.fill)); got != c.q || name != "anthropic-default" {
			t.Errorf("quality(%v) = %d %s, want %d", c.fill, got, name, c.q)
		}
	}
	if got, _ := ptEstimateQualityWithCurve(pyI(0)); got != 98 {
		t.Errorf("int fill: %d", got)
	}
	for f, want := range map[float64]string{0.49: "PEAK ZONE", 0.5: "DEGRADATION STARTING", 0.7: "QUALITY DROPPING", 0.8: "SEVERE"} {
		if got := ptDegradationBand(pyFl(f)); got != want {
			t.Errorf("band(%v) = %s", f, got)
		}
	}
	for s, want := range map[int64]string{100: "S", 90: "S", 89: "A", 80: "A", 70: "B", 55: "C", 54: "D", 40: "D", 39: "F", -3: "F"} {
		if got := ptScoreToGrade(s); got != want {
			t.Errorf("grade(%d) = %s", s, got)
		}
	}
}
