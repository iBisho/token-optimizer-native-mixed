package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const pcDynSID = pcPostSID

func pcDynPayload(sid string) []byte {
	return []byte(`{"hook_event_name": "PreCompact", "trigger": "auto", "session_id": "` + sid + `"}`)
}

func pcDynRun(t *testing.T, payload []byte) (string, bool) {
	t.Helper()
	var out, errb bytes.Buffer
	ptWhy = ""
	ok := pcNativeTo("dynamic", payload, "", hookPlan{}, time.Now(), &out, &errb)
	return out.String(), ok
}

// pcDynSeed opens the session's store, runs fn on its connection and commits.
func pcDynSeed(t *testing.T, snap, sid string, fn func(db *pyDB)) {
	t.Helper()
	s := newPtStore(snap, sid)
	defer s.close()
	db, err := s.connect()
	if err != nil {
		t.Fatal(err)
	}
	fn(db)
	if err := db.commit(); err != nil {
		t.Fatal(err)
	}
}

func pcMustExec(t *testing.T, db *pyDB, sql string, args ...any) {
	t.Helper()
	if _, err := db.exec(sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestPcDynamicFallbacks(t *testing.T) {
	b := newUPSBox(t)
	for name, payload := range map[string]string{
		"no session":    `{}`,
		"empty session": `{"session_id": ""}`,
		"numeric":       `{"session_id": 5}`,
		"list":          `{"session_id": ["a"]}`,
		"empty store":   string(pcDynPayload(pcDynSID)),
	} {
		out, ok := pcDynRun(t, []byte(payload))
		if !ok {
			t.Fatalf("%s handed off: %s", name, ptHandOffReason("?"))
		}
		if out != pcStaticFallback+"\n" {
			t.Errorf("%s printed %q", name, out)
		}
	}
	// the empty store was created, as SessionStore does
	if _, err := os.Stat(filepath.Join(b.snap, "session-store", pcDynSID+".db")); err != nil {
		t.Errorf("store not created: %v", err)
	}
	t.Setenv("CLAUDE_SESSION_ID", "")
}

func TestPcDynamicHandOffs(t *testing.T) {
	newUPSBox(t)
	for name, payload := range map[string]string{
		"odd id":        `{"session_id": "bad id/x"}`,
		"newline id":    `{"session_id": "abc\n"}`,
		"not an object": `[1]`,
	} {
		if _, ok := pcDynRun(t, []byte(payload)); ok {
			t.Errorf("%s answered natively", name)
		}
		if ptWhy == "" {
			t.Errorf("%s: no reason noted", name)
		}
	}
}

func TestPcDynamicEnvSession(t *testing.T) {
	newUPSBox(t)
	t.Setenv("CLAUDE_SESSION_ID", "")
	out, ok := pcDynRun(t, []byte(`{"session_id": 0}`)) // falsy: the environment is used
	if !ok || out != pcStaticFallback+"\n" {
		t.Fatalf("%v %q", ok, out)
	}
	t.Setenv("CLAUDE_SESSION_ID", "bad id/x")
	if _, ok := pcDynRun(t, []byte(`{}`)); ok {
		t.Error("an odd id from the environment answered natively")
	}
}

func TestPcDynamicGuidance(t *testing.T) {
	b := newUPSBox(t)
	main := filepath.Join(b.home, "proj", "main.go")
	util := filepath.Join(b.home, "proj", "util.go")
	oldGo := filepath.Join(b.home, "proj", "old.go")
	edited := filepath.Join(b.home, "proj", "edited.go")
	pcDynSeed(t, b.snap, pcDynSID, func(db *pyDB) {
		for _, f := range []struct {
			path   string
			reads  int64
			tokens int64
			access float64
		}{{main, 3, 400, 9}, {util, 3, 300, 8}, {edited, 2, 250, 7}, {oldGo, 1, 900, 1}} {
			pcMustExec(t, db, "INSERT INTO file_reads (file_path, mtime_ns, size_bytes, tokens_est, read_count, last_access) VALUES (?, 1, 2, ?, ?, ?)",
				f.path, f.tokens, f.reads, f.access)
		}
		pcMustExec(t, db, "INSERT INTO tool_outputs (tool_use_id, tool_name, tool_type, command_or_path, output_hash, output_chars, output_tokens_est, timestamp) "+
			"VALUES ('t1', 'Bash', 'bash', 'go test ./...', 'h', 4800, 1200, 1.0)")
		pcMustExec(t, db, "INSERT INTO context_intel_events (tool_name, tool_use_id, summary, output_chars, timestamp) VALUES "+
			"('Bash', 't1', 'tests ran\nERR: boom in main.go', 10, 2.0)")
		for k, v := range map[string]string{
			"current_mode":      "debug",
			"session_decisions": `["use sqlite", "keep the hook quiet"]`,
			"quality_score":     "41.6",
		} {
			pcMustExec(t, db, "INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", k, v)
		}
		// edited.go carries edit evidence: protected whatever the corpus says
		pcMustExec(t, db, "INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, '1')", "checkpoint_edit:"+pcSha(edited))
	})
	b.checkpoint(t, pcDynSID+"-20261201-120000-u0123456789abcdef-stop.md",
		"# Checkpoint\n\n## Active\nported the dynamic compaction hint natively\n",
		`{"task_state": {"objective": {"text": "port the hooks"}, `+
			`"requirements": [{"text": "finish the old.go cleanup", "status": "Completed"}, {"text": "keep main.go stable", "status": "open"}]}}`,
		2*time.Hour)

	out, ok := pcDynRun(t, pcDynPayload(pcDynSID))
	if !ok {
		t.Fatalf("handed off: %s", ptHandOffReason("?"))
	}
	short := func(p string) string { return strings.ReplaceAll(p, b.home, "~") }
	want := []string{
		"COMPACTION GUIDANCE (session-specific, mode=debug):\n" +
			"Focus: preserve error messages, stack traces, and the investigated file. Drop unrelated reads.\n",
		"\nCRITICAL DECISIONS (preserve verbatim, never summarize away):\n  - use sqlite\n  - keep the hook quiet\n",
		"\nACTIVE ERRORS (preserve for debugging continuity):\n  - ERR: boom in main.go\n",
		"\nPRESERVE - Open work and repeatedly-read files:\n  - " + short(main) + " (read 3x)\n  - " + short(util) + " (read 3x)\n  - " + short(edited) + " (read 2x)\n",
		"\nPRESERVE - Key findings from tool outputs:\n  - tests ran\n",
		"\nPRESERVE - High-value tool outputs:\n  - go test ./... (1200 tokens)\n",
		"\nDROP - Safe to discard (referenced only by closed work; re-read the path if needed):\n  - " + short(oldGo) +
			" (read 1x, ~900 tokens) — safe to drop; re-read " + short(oldGo) + " if it turns out to matter\n",
		"\nAlways preserve the specific next step with enough detail to continue without asking.\n",
		"\nWARNING: Context quality has degraded (42/100). Consider starting a new session or compacting with focused instructions for your current task.\n",
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in:\n%s", w, out)
		}
	}
	if !strings.HasSuffix(out, "task.\n") {
		t.Errorf("tail: %q", out[max(0, len(out)-60):])
	}

	s := newPtStore(b.snap, pcDynSID)
	defer s.close()
	v, has, err := s.getMeta("compact_anchor")
	if err != nil || !has || v != `{"errors": ["ERR: boom in main.go"], "decisions": ["use sqlite", "keep the hook quiet"]}` {
		t.Errorf("anchor %v %v %v", v, has, err)
	}

	// A second PreCompact merges into the persisted anchor instead of starting over.
	pcDynSeed(t, b.snap, pcDynSID, func(db *pyDB) {
		pcMustExec(t, db, "INSERT OR REPLACE INTO session_meta (key, value) VALUES ('session_decisions', ?)", `["use sqlite", "ship it"]`)
		pcMustExec(t, db, "INSERT INTO context_intel_events (tool_name, tool_use_id, summary, output_chars, timestamp) VALUES ('Bash', 't2', 'ERR: second', 10, 3.0)")
	})
	if _, ok := pcDynRun(t, pcDynPayload(pcDynSID)); !ok {
		t.Fatalf("second run handed off: %s", ptHandOffReason("?"))
	}
	v, _, _ = s.getMeta("compact_anchor")
	if v != `{"errors": ["ERR: boom in main.go", "ERR: second"], "decisions": ["use sqlite", "keep the hook quiet", "ship it"]}` {
		t.Errorf("merged anchor %v", v)
	}
}

// pcSha is the sha256 fingerprint was_file_edited looks the path up by.
func pcSha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestPcDynamicCap(t *testing.T) {
	b := newUPSBox(t)
	pcDynSeed(t, b.snap, pcDynSID, func(db *pyDB) {
		for i := 0; i < 8; i++ {
			pcMustExec(t, db, "INSERT INTO file_reads (file_path, mtime_ns, size_bytes, tokens_est, read_count, last_access) VALUES (?, 1, 2, 1, 5, ?)",
				filepath.Join(b.home, strings.Repeat("d", 400), "f"+strconv.Itoa(i)+".go"), float64(i))
		}
	})
	out, ok := pcDynRun(t, pcDynPayload(pcDynSID))
	if !ok {
		t.Fatalf("handed off: %s", ptHandOffReason("?"))
	}
	body := strings.TrimSuffix(out, "\n")
	if len([]rune(body)) != pcDynamicCap || !strings.HasSuffix(body, "...") {
		t.Errorf("length %d, tail %q", len([]rune(body)), body[max(0, len(body)-20):])
	}
}

func TestPcFindWord(t *testing.T) {
	for _, c := range []struct {
		text, base string
		want       bool
	}{
		{"edit main.go now", "main.go", true},
		{"src/main.go.bak", "main.go", false},
		{"my-main.go", "main.go", false},
		{"xmain.go main.go", "main.go", true},
		{"main.go", "main.go", true},
		{"a_main.go", "main.go", false},
		{"файл main.go", "main.go", true},
		{"файлmain.go", "main.go", false},
	} {
		if got := pcFindWord(c.text, c.base); got != c.want {
			t.Errorf("%q in %q: %v", c.base, c.text, got)
		}
	}
}

func TestPcPyFloat(t *testing.T) {
	for in, want := range map[string]struct {
		f     float64
		valid bool
	}{"41.6": {41.6, true}, " 7 ": {7, true}, "1e2": {100, true}, ".5": {0.5, true}, "5.": {5, true},
		"abc": {0, false}, "": {0, false}, "1 2": {0, false}, "--1": {0, false}} {
		f, valid := pcPyFloat(in)
		if valid != want.valid || (valid && f != want.f) {
			t.Errorf("%q: %v %v", in, f, valid)
		}
	}
	if f, ok := pcPyFloat("-Infinity"); !ok || pcFmtQuality(f) != "-inf" {
		t.Errorf("-Infinity: %v %v", f, ok)
	}
	if got := pcFmtQuality(59.5); got != "60" { // ties to even, as format(59.5, ".0f")
		t.Errorf("59.5 -> %s", got)
	}
}

// The Python constants this port copies, checked against the Python source.
func TestPcDynamicConstants(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	read := func(rel string) string {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	measure := read("skills/token-optimizer/scripts/measure.py")
	for _, w := range []string{
		"_DYNAMIC_COMPACT_CAP = 2500",
		`"COMPACTION GUIDANCE: Preserve code changes, key decisions, "`,
		`"and file paths. Discard intermediate attempts, explanations, "`,
		`"and verbose tool output."`,
		"_COMPACT_CAPTURE_BUDGET_DEFAULT_S = 14",
	} {
		if !strings.Contains(measure, w) {
			t.Errorf("measure.py lost %q: re-check native/toidx/pc_dynamic.go and pc_capture.go", w)
		}
	}
	for mode, hint := range pcModeHints {
		if hint != "" && !strings.Contains(measure, `"`+mode+`": "`+hint+`"`) {
			t.Errorf("measure.py mode hint %q changed", mode)
		}
	}
	if !strings.Contains(measure, `"general": ""`) {
		t.Error("measure.py general hint changed")
	}
	for name, v := range map[string]int{
		"_COMPACT_BUMP_WINDOW_S":              60,
		"_COMPACT_BOUNDARY_FRESH_S":           pcBoundaryFreshS,
		"_COMPACT_TAIL_BYTES":                 pcCompactTailBytes,
		"_NUDGE_FOLLOWTHROUGH_WINDOW_SECONDS": pcFollowWindowS,
	} {
		m := regexp.MustCompile(`(?m)^` + name + `\s*=\s*([^#\n]+)`).FindStringSubmatch(measure + read("skills/token-optimizer/scripts/_measure/nudge_followthrough.py"))
		if m == nil {
			t.Errorf("%s not found in the Python source", name)
			continue
		}
		if got := pcEvalInt(strings.TrimSpace(m[1])); got != v {
			t.Errorf("%s: Python %q, Go %d", name, m[1], v)
		}
	}
	runtime := read("skills/token-optimizer/scripts/hook_runtime.py")
	for name, v := range map[string]float64{"BUDGET_POSTTOOL_MEASURE": pcDynamicBudgetS, "BUDGET_PRECOMPACT_CAPTURE": 15.0} {
		if !strings.Contains(runtime, name+" = "+strconv.FormatFloat(v, 'f', 1, 64)) {
			t.Errorf("hook_runtime.py %s is not %v", name, v)
		}
	}
	// cli.py: the dynamic branch reads the payload with the default cap and
	// takes session_id or $CLAUDE_SESSION_ID.
	cli := read("skills/token-optimizer/scripts/_measure/cli.py")
	for _, w := range []string{
		`elif _measure_facade.args[0] == "dynamic-compact-instructions":` + "\n" +
			`        _measure_facade.hook_input = _measure_facade._read_stdin_hook_input()` + "\n" +
			`        _measure_facade.sid = _measure_facade.hook_input.get("session_id") or _measure_facade.os.environ.get("CLAUDE_SESSION_ID", "")` + "\n" +
			`        _measure_facade.dynamic_compact_instructions(session_id=_measure_facade.sid)`,
	} {
		if !strings.Contains(strings.ReplaceAll(cli, "\r\n", "\n"), w) {
			t.Errorf("cli.py dynamic branch changed: re-check native/toidx/pc_dynamic.go")
		}
	}
}

// pcEvalInt evaluates the small integer expressions the constants are written
// as: "60", "10 * 60", "4 << 20".
func pcEvalInt(expr string) int {
	if a, b, ok := strings.Cut(expr, "<<"); ok {
		x, err1 := strconv.Atoi(strings.TrimSpace(a))
		y, err2 := strconv.Atoi(strings.TrimSpace(b))
		if err1 != nil || err2 != nil {
			return -1
		}
		return x << y
	}
	n := 1
	for _, f := range strings.Split(expr, "*") {
		v, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil {
			return -1
		}
		n *= v
	}
	return n
}
