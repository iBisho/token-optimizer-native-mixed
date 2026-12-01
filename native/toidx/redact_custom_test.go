package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestRdRedosLintMatchesPython: expectations printed by
// credential_patterns._redos_lint(...) is not None for each source.
func TestRdRedosLintMatchesPython(t *testing.T) {
	cases := []struct {
		src    string
		reject bool
	}{
		{`MYCO-[0-9]{8}`, false}, {`(x+x+)+y`, true}, {`(a|aa)+`, true}, {`((ab)+)+`, true},
		{`(?:a|b)+c`, false}, {`(a|b)+c`, false}, {`(ab|ac)+`, true}, {`(a*)*`, true},
		{`(?P<keep>tok=)[A-Z]{10,}`, false}, {`\bfoo\d+\b`, false}, {`[A-Z]{3}-(\d+-)+x`, true},
		{`(\d+-)+x`, true}, {`(?i)abc+`, false}, {`abc{2,}d`, false}, {`(?:foo|)+bar`, true},
		{`(?=a)(b+)+`, true}, {`(?P<n>a)(?P=n)x`, false}, {`a{,3}`, false}, {`x{2,}?y`, false},
		{`(a{2,})+b`, true}, {`(a{2})+b`, false}, {`[(]+(a)+`, false}, {`(?#comment)(a+)+b`, true},
		{`(?<=x)(y+)+z`, true}, {`((a)|b)+`, false}, {`(.)+`, false}, {`(\w+)+`, true},
		{`(?:\\|x)+`, false}, {`(a|)+b`, true}, {`(a|b|a)*c`, true}, {`(?:ab)+(?:cd)+`, false},
		{`\(a+\)+`, false}, {`(?s:a+)+`, true}, {`(?i:ab|aB)*`, true}, {`x(a?)+`, false},
		{`[]a]+(b+)+`, true}, {`[^]a]+(b+)+`, true}, {`(a{1,3})+`, false}, {`(a+?)+`, true},
		{`abc|`, false}, {`(`, false}, {`)a(b+)+`, true},
	}
	for _, c := range cases {
		if got := rdRedosLint(c.src); got != c.reject {
			t.Errorf("rdRedosLint(%q) = %v, Python rejects = %v", c.src, got, c.reject)
		}
	}
}

func rdWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// rdSeedPatterns writes <claude>/token-optimizer/redact-patterns.json and, when
// verdicts is not "", the probe cache record for that file's hash.
func rdSeedPatterns(t *testing.T, claude, patterns, verdicts string) string {
	t.Helper()
	dir := filepath.Join(claude, "token-optimizer")
	rdWriteFile(t, filepath.Join(dir, "redact-patterns.json"), patterns)
	sum := sha256.Sum256([]byte(patterns))
	hash := hex.EncodeToString(sum[:])
	if verdicts != "" {
		rdWriteFile(t, filepath.Join(dir, "redact-probe-cache.json"),
			`{"`+hash+`": {"verdicts": `+verdicts+`, "complete": true, "probed_at": "2026-01-01T00:00:00+00:00"}}`)
	}
	rdCustomReset()
	return hash
}

func TestRdCustomLoadAndRedact(t *testing.T) {
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	patterns := `{"patterns": [{"regex": "MYCO-[0-9]{8}", "label": "MyCo [id]\n"}, ` +
		`{"regex": "(?P<keep>tok=)[A-Z]{10,}", "label": "tok"}, "AKIA[0-9A-Z]{16}", "MYCO-[0-9]{8}", ` +
		`{"regex": "secret-[a-z]{6,}", "ignore_case": true}]}`

	// No cached probe verdicts yet: Python probes once, so this hands off.
	hash := rdSeedPatterns(t, claude, patterns, "")
	if _, why := rdCustomLoad(); why != rdWhyCustom {
		t.Fatalf("no probe cache: why = %q, want %q", why, rdWhyCustom)
	}
	if !customRedactionInPlay() || ptRedactStatusSure() {
		t.Error("no probe cache: want customRedactionInPlay and !ptRedactStatusSure")
	}
	if _, ok := redactCredentials("MYCO-12345678", false); ok {
		t.Error("redactCredentials must hand off while the probe is not cached")
	}

	hash = rdSeedPatterns(t, claude, patterns, `{"1": null, "2": null, "5": null}`)
	st, why := rdCustomLoad()
	if why != "" {
		t.Fatalf("with probe cache: why = %q", why)
	}
	if len(st.patterns) != 3 || st.duplicates != 2 || st.sha != hash {
		t.Fatalf("patterns=%d duplicates=%d sha=%q, want 3, 2, %q", len(st.patterns), st.duplicates, st.sha, hash)
	}
	if got := st.patterns[0].label; got != "MyCo id" {
		t.Errorf("label = %q, want %q (brackets and control characters dropped)", got, "MyCo id")
	}
	for i, wantFlags := range []int{32, 32, 32 | reI} {
		if st.patterns[i].flags != wantFlags {
			t.Errorf("pattern %d flags = %d, want %d", i, st.patterns[i].flags, wantFlags)
		}
	}
	if !st.patterns[1].keep || st.patterns[0].keep {
		t.Error("keep group detection")
	}
	if customRedactionInPlay() || !ptRedactStatusSure() {
		t.Error("loaded natively: want !customRedactionInPlay and ptRedactStatusSure")
	}

	redact := func(in string) string {
		t.Helper()
		out, ok := redactCredentials(in, false)
		if !ok {
			t.Fatalf("redactCredentials(%q): ok=false", in)
		}
		return out
	}
	// Python: custom patterns first (in file order), then the built-ins.
	for in, want := range map[string]string{
		"id MYCO-12345678 and AKIAIOSFODNN7EXAMPLE":   "id [CREDENTIAL REDACTED: MyCo id] and [CREDENTIAL REDACTED: AWS access key]",
		"x tok=ABCDEFGHIJKL y":                        "x tok=[CREDENTIAL REDACTED: tok] y",
		"a SECRET-abcdefg b":                          "a [CREDENTIAL REDACTED: custom pattern] b",
		"keep [CREDENTIAL REDACTED: MyCo id] MYCO-1":  "keep [CREDENTIAL REDACTED: MyCo id] MYCO-1",
		"[CREDENTIAL REDACTED: z] MYCO-12345678 tail": "[CREDENTIAL REDACTED: z] [CREDENTIAL REDACTED: MyCo id] tail",
		"nothing here":                                "nothing here",
	} {
		if got := redact(in); got != want {
			t.Errorf("redact(%q)\n got %q\nwant %q", in, got, want)
		}
	}

	// The status file: path under the Claude home, the file's hash, the counts.
	now := time.Date(2026, 11, 29, 10, 20, 30, 0, time.UTC)
	if !writeRedactStatus(now) {
		t.Fatal("writeRedactStatus = false")
	}
	got, err := os.ReadFile(filepath.Join(claude, "token-optimizer", "redact-patterns-status.json"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(got), "\r\n", "\n")
	src := strings.ReplaceAll(filepath.Join(claude, "token-optimizer", "redact-patterns.json"), `\`, `\\`)
	want := "{\n  \"source\": \"" + src + "\",\n  \"sha256\": \"" + hash + "\",\n  \"active\": true,\n  \"failure\": null,\n" +
		"  \"patterns_loaded\": 3,\n  \"entries_rejected\": 0,\n  \"duplicates_skipped\": 2,\n" +
		"  \"errors\": [],\n  \"updated_at\": \"2026-11-29T10:20:30+00:00\"\n}"
	if text != want {
		t.Errorf("status file\n got %q\nwant %q", text, want)
	}
}

// TestRdCustomRejections: every shape Python rejects (or this port cannot prove
// equal) makes the load hand off.
func TestRdCustomRejections(t *testing.T) {
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	for name, entry := range map[string]string{
		"empty match":          `"a*"`,
		"single characters":    `"[a-z]"`,
		"most of a paragraph":  `"[a-z ]+"`,
		"redos lint":           `"(x+x+)+y"`,
		"invalid regex":        `"(unclosed"`,
		"empty regex":          `"  "`,
		"too long":             `"` + strings.Repeat("a", 1001) + `"`,
		"non-ASCII regex":      `"caf\u00e9-[0-9]{6}"`,
		"ignore_case a string": `{"regex": "ABC-[0-9]{5}", "ignore_case": "yes"}`,
		"a number":             `5`,
		"inline (?x)":          `"(?x) ABC-[0-9]{5}"`,
		"\\B":                  `"\\BAB[0-9]{6}"`,
		"unpaired surrogate":   `{"regex": "ABC-[0-9]{5}", "label": "a\ud800"}`,
	} {
		rdSeedPatterns(t, claude, `{"patterns": [`+entry+`]}`, `{}`)
		if _, why := rdCustomLoad(); why != rdWhyCustom {
			t.Errorf("%s: why = %q, want hand-off", name, why)
		}
	}
	for name, body := range map[string]string{
		"not json":          `{"patterns": [`,
		"not an object":     `[]`,
		"no patterns list":  `{"pattern": []}`,
		"patterns not list": `{"patterns": {}}`,
		"201 entries":       `{"patterns": [` + strings.TrimSuffix(strings.Repeat(`"ABC-[0-9]{5}",`, 201), ",") + `]}`,
	} {
		rdSeedPatterns(t, claude, body, `{}`)
		if _, why := rdCustomLoad(); why != rdWhyCustom {
			t.Errorf("%s: why = %q, want hand-off", name, why)
		}
	}
	// A probe verdict that rejects the pattern.
	rdSeedPatterns(t, claude, `{"patterns": ["ABC-[0-9]{5}"]}`, `{"1": "safety probe timed out"}`)
	if _, why := rdCustomLoad(); why != rdWhyCustom {
		t.Errorf("probe rejection: why = %q", why)
	}
	// A BOM and a duplicate-only file need no probe.
	rdSeedPatterns(t, claude, "\ufeff"+`{"patterns": ["AKIA[0-9A-Z]{16}"]}`, "")
	if st, why := rdCustomLoad(); why != "" || len(st.patterns) != 0 || st.duplicates != 1 {
		t.Errorf("BOM + built-in duplicate: why=%q st=%+v", why, st)
	}
}

// TestRdCustomPathResolution: the env var, then the settings.json env block,
// then the default file; a quoted value loses one quote pair.
func TestRdCustomPathResolution(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path rules")
	}
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || strings.ContainsAny(dir, "$%") {
		t.Skip("temp dir spelled with a character the plain-path rule refuses")
	}
	explicit := filepath.Join(dir, "mine.json")
	rdWriteFile(t, explicit, `{"patterns": ["AKIA[0-9A-Z]{16}"]}`)

	t.Setenv(rdCustomEnv, "  "+explicit+"  ")
	if st, why := rdCustomLoad(); why != "" || st.source != explicit || st.duplicates != 1 {
		t.Fatalf("env var: why=%q st=%+v", why, st)
	}
	t.Setenv(rdCustomEnv, `"`+explicit+`"`)
	if st, why := rdCustomLoad(); why != "" || st.source != explicit {
		t.Fatalf("quoted env var: why=%q st=%+v", why, st)
	}
	t.Setenv(rdCustomEnv, `""`)
	if st, why := rdCustomLoad(); why != "" || st.source != filepath.Join(claude, "token-optimizer", "redact-patterns.json") {
		t.Fatalf("empty quoted env var is the default: why=%q st=%+v", why, st)
	}
	for _, bad := range []string{`relative.json`, `%APPDATA%\x.json`, `~\x.json`, `$HOME\x.json`, `C:\a\..\b.json`,
		explicit + `x`} { // the last: a missing explicit file is a failed load
		t.Setenv(rdCustomEnv, bad)
		if _, why := rdCustomLoad(); why != rdWhyCustom {
			t.Errorf("env %q: why = %q, want hand-off", bad, why)
		}
	}

	t.Setenv(rdCustomEnv, "")
	settings, _ := json.Marshal(map[string]any{"env": map[string]any{rdCustomEnv: explicit}})
	rdWriteFile(t, filepath.Join(claude, "settings.json"), string(settings))
	if st, why := rdCustomLoad(); why != "" || st.source != explicit {
		t.Fatalf("settings env block: why=%q st=%+v", why, st)
	}
	for body, wantWhy := range map[string]string{
		`{"env": {"` + rdCustomEnv + `": 5}}`:         rdWhyCustom, // str(5): not followed
		`{"env": {"` + rdCustomEnv + `": null}}`:      "",
		`{"env": {"` + rdCustomEnv + `": ""}}`:        "",
		`{"env": []}`:                                 "",
		`[]`:                                          "",
		`not json`:                                    "",
		"\ufeff" + `{"env": {"X": "1"}}`:              "",          // json.load rejects the BOM: no value
		`{"env": {"` + rdCustomEnv + `": "a\ud800"}}`: rdWhyCustom, // lone surrogate: not followed
	} {
		rdWriteFile(t, filepath.Join(claude, "settings.json"), body)
		if st, why := rdCustomLoad(); why != wantWhy || (why == "" && st.source != filepath.Join(claude, "token-optimizer", "redact-patterns.json")) {
			t.Errorf("settings %q: why=%q st=%+v, want why %q", body, why, st, wantWhy)
		}
	}
}

// TestRdClaudeConfigDir: a CLAUDE_CONFIG_DIR install is native when Python
// resolves it silently to the same spelling, and hands off otherwise.
func TestRdClaudeConfigDir(t *testing.T) {
	rdIsolateHome(t)
	cfg, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if home, why := rdClaudeHome(); why != "" || home != cfg {
		t.Errorf("plain directory: home=%q why=%q", home, why)
	}
	if runtime.GOOS == "windows" {
		t.Setenv("CLAUDE_CONFIG_DIR", strings.ToLower(cfg))
		if strings.ToLower(cfg) != cfg {
			if _, why := rdClaudeHome(); why == "" {
				t.Error("a differently cased spelling prints differently in Python: want hand-off")
			}
		}
	}
	for _, bad := range []string{filepath.Join(cfg, "missing"), "relative", "~", "~\\x", "  "} {
		t.Setenv("CLAUDE_CONFIG_DIR", bad)
		_, why := rdClaudeHome()
		if bad == "  " {
			if why != "" {
				t.Errorf("blank CLAUDE_CONFIG_DIR is unset: why=%q", why)
			}
			continue
		}
		if why != rdWhyHome {
			t.Errorf("CLAUDE_CONFIG_DIR %q: why = %q, want %q", bad, why, rdWhyHome)
		}
	}
	// Patterns and the status file live under the configured directory.
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	rdSeedPatterns(t, cfg, `{"patterns": ["ABC-[0-9]{5}"]}`, `{"1": null}`)
	st, why := rdCustomLoad()
	if why != "" || len(st.patterns) != 1 || st.dir != filepath.Join(cfg, "token-optimizer") {
		t.Fatalf("patterns under CLAUDE_CONFIG_DIR: why=%q st=%+v", why, st)
	}
	if out, ok := redactCredentials("see ABC-12345", false); !ok || out != "see [CREDENTIAL REDACTED: custom pattern]" {
		t.Errorf("redact = %q %v", out, ok)
	}
}
