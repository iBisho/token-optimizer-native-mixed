package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPreReadNativePins(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, pin := range prrNativePins {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(pin.rel)))
		if err != nil {
			t.Fatal(err)
		}
		if got := gitBlobID(data); got != pin.blob {
			t.Errorf("%s changed: blob %s, pinned %s", pin.rel, got, pin.blob)
		}
	}
	if !pinsMatch(root, prrNativePins) {
		t.Fatal("pinsMatch(repo root) = false")
	}
}

func TestPreReadEligible(t *testing.T) {
	if !prrEligible(prrScriptRel, []string{"--quiet"}) {
		t.Error("the hooks.json command must be eligible")
	}
	for _, args := range [][]string{nil, {"--clear", "--quiet"}, {"--invalidate"}, {"--quiet", "--x"}} {
		if prrEligible(prrScriptRel, args) {
			t.Errorf("%v must not be eligible", args)
		}
	}
	if prrEligible("hooks/posttooluse_runner.py", []string{"--quiet"}) {
		t.Error("another script must not be eligible")
	}
}

// prrRun feeds one payload to the native entry; native=false when it is handed off.
func prrRun(t *testing.T, payload string) (stdout, stderr string, native bool) {
	t.Helper()
	var out, errb bytes.Buffer
	native = prrNativeTo([]byte(payload), time.Now(), &out, &errb)
	return out.String(), errb.String(), native
}

func prrPayload(session, tool, path string, extra string) string {
	return `{"hook_event_name":"PreToolUse","tool_name":"Read","session_id":"` + session + `","tool_use_id":"` + tool +
		`","tool_input":{"file_path":` + pyDumps(path, true, false) + extra + `}}`
}

func prrStoreRow(t *testing.T, snap, sid, query string, args ...any) []any {
	t.Helper()
	db, ok := pyConnectRO(filepath.Join(snap, "session-store", sid+".db"), time.Second)
	if !ok {
		t.Fatalf("no store for %s", sid)
	}
	defer db.close()
	row, err := db.queryRow(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestPreReadPlanDecisions(t *testing.T) {
	_, home := ptSandbox(t)
	small := filepath.Join(home, "notes.txt")
	write(t, small, "hello\n")
	bigPy := filepath.Join(home, "big.py")
	write(t, bigPy, strings.Repeat("value = 1  # padding padding padding\n", 800))
	cases := []struct {
		name    string
		payload string
		native  bool
	}{
		{"small text first read", prrPayload("s1", "t1", small, ""), true},
		{"empty payload", ``, true},
		{"empty object", `{}`, true},
		{"not a Read", `{"tool_name":"","session_id":"s1"}`, true},
		{"another tool", `{"tool_name":"Edit","session_id":"s1"}`, false},
		{"no file path", `{"tool_name":"Read","session_id":"s1","tool_use_id":"t9","tool_input":{}}`, true},
		{"tool_input is not an object", `{"tool_name":"Read","session_id":"s1","tool_input":"x"}`, false},
		{"relative path", prrPayload("s1", "t2", "notes.txt", ""), false},
		{"missing file", prrPayload("s1", "t2", filepath.Join(home, "nope.txt"), ""), false},
		{"bad session id", prrPayload("bad id", "t2", small, ""), false},
		{"big python first read (skeleton)", prrPayload("s1", "t3", bigPy, ""), false},
		{"big python ranged first read", prrPayload("s1", "t4", bigPy, `,"offset":10,"limit":20`), true},
		{"odd offset text", prrPayload("s1", "t5", small, `,"offset":"abc"`), false},
		{"json array payload", `[1]`, false},
	}
	for _, c := range cases {
		if _, _, native := prrRun(t, c.payload); native != c.native {
			t.Errorf("%s: native = %v (%s), want %v", c.name, native, prrWhy, c.native)
		}
	}
}

func TestPreReadLedger(t *testing.T) {
	snap, home := ptSandbox(t)
	file := filepath.Join(home, "notes.txt")
	write(t, file, "line one\nline two\n")
	real, _ := ptResolveExisting(file)

	// First read: a file_reads row, cached content, a decision, a funnel row.
	if out, errs, native := prrRun(t, prrPayload("sess1", "tool1", file, "")); !native || out != "" || errs != "" {
		t.Fatalf("first read: native=%v out=%q err=%q why=%s", native, out, errs, prrWhy)
	}
	row := prrStoreRow(t, snap, "sess1", "SELECT read_count, ranges_seen, last_tool_use_id, content_hash, last_replacement_type FROM file_reads WHERE file_path = ?", real)
	if row == nil || row[0] != int64(1) || row[1] != "[[0, 0]]" || row[2] != "tool1" || row[3] != ptSHA256Hex("line one\nline two\n") || row[4] != "" {
		t.Fatalf("first read row: %v", row)
	}
	if c := prrStoreRow(t, snap, "sess1", "SELECT content FROM cached_content WHERE file_path = ?", real); c == nil || c[0] != "line one\nline two\n" {
		t.Fatalf("cached content: %v", c)
	}
	// The same tool id again is the same call.
	if _, _, native := prrRun(t, prrPayload("sess1", "tool1", file, "")); !native {
		t.Fatal("duplicate not native")
	}
	if row = prrStoreRow(t, snap, "sess1", "SELECT read_count FROM file_reads WHERE file_path = ?", real); row[0] != int64(1) {
		t.Fatalf("duplicate bumped read_count: %v", row)
	}
	// An unchanged re-read of an unsupported language is let through, counted.
	if out, _, native := prrRun(t, prrPayload("sess1", "tool2", file, "")); !native || out != "" {
		t.Fatalf("re-read: native=%v out=%q why=%s", native, out, prrWhy)
	}
	row = prrStoreRow(t, snap, "sess1", "SELECT read_count, last_structure_reason, last_tool_use_id FROM file_reads WHERE file_path = ?", real)
	if row[0] != int64(2) || row[1] != "unsupported_language" || row[2] != "tool2" {
		t.Fatalf("re-read row: %v", row)
	}
	// The whole-file read covers every range: the ranged re-read takes the same
	// nonblocking path and leaves the ranges alone.
	if _, _, native := prrRun(t, prrPayload("sess1", "tool3", file, `,"offset":5,"limit":3`)); !native {
		t.Fatal("ranged re-read not native")
	}
	row = prrStoreRow(t, snap, "sess1", "SELECT read_count, ranges_seen FROM file_reads WHERE file_path = ?", real)
	if row[0] != int64(3) || row[1] != "[[0, 0]]" {
		t.Fatalf("ranged row: %v", row)
	}

	// The decisions log: one line per call that decided something.
	data, err := os.ReadFile(filepath.Join(snap, "read-cache", "decisions", "sess1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(data), "\r\n", "\n")), "\n")
	if len(lines) != 4 || !strings.Contains(lines[0], `"reason": "first_read"`) || !strings.Contains(lines[1], `"reason": "same_tool_use_id"`) ||
		!strings.Contains(lines[2], `"reason": "redundant_read_2"`) || !strings.Contains(lines[2], `"reason_code": "unsupported_language"`) {
		t.Fatalf("decisions: %s", data)
	}
	if !strings.HasPrefix(lines[0], `{"action`) && !strings.HasPrefix(lines[0], `{"actual_substitution": false, "confidence`) && !strings.HasPrefix(lines[0], `{"actual_substitution": false, "decision": "allow"`) {
		t.Fatalf("decision keys are not sorted: %s", lines[0])
	}
	// The funnel: hashed ids, one row per call with a tool id.
	fd, err := os.ReadFile(filepath.Join(snap, "diagnostics", "structure_funnel.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	frows := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(fd), "\r\n", "\n")), "\n")
	if len(frows) != 4 || !strings.Contains(frows[0], `"state_found":false`) || !strings.Contains(frows[0], `"exit_reason":"first_read"`) ||
		!strings.Contains(frows[1], `"exit_reason":"duplicate_tool_use"`) || !strings.Contains(frows[2], `"exit_reason":"nonblocking"`) ||
		!strings.Contains(frows[2], `"structure_reason":"unsupported_language"`) || strings.Contains(string(fd), "sess1") {
		t.Fatalf("funnel: %s", fd)
	}
}

func TestPreReadChangedFile(t *testing.T) {
	snap, home := ptSandbox(t)
	file := filepath.Join(home, "data.txt")
	write(t, file, "old\n")
	real, _ := ptResolveExisting(file)
	if _, _, native := prrRun(t, prrPayload("sessc", "a", file, "")); !native {
		t.Fatalf("first read: %s", prrWhy)
	}
	// An edit outside Claude changes the file: Python would serve a delta, so the call is handed off.
	write(t, file, "new content\n")
	later := time.Now().Add(time.Hour)
	_ = os.Chtimes(file, later, later)
	if _, _, native := prrRun(t, prrPayload("sessc", "b", file, "")); native || prrWhy != "delta" {
		t.Fatalf("changed file: native=%v why=%q", native, prrWhy)
	}
	// A touch without a change: the hash matches, the row refreshes.
	write(t, file, "old\n")
	_ = os.Chtimes(file, later.Add(time.Hour), later.Add(time.Hour))
	if _, _, native := prrRun(t, prrPayload("sessc", "c", file, "")); !native {
		t.Fatalf("touched file: %s", prrWhy)
	}
	row := prrStoreRow(t, snap, "sessc", "SELECT read_count, ranges_seen, mtime_ns FROM file_reads WHERE file_path = ?", real)
	if row[0] != int64(2) || row[1] != "[[0, 0]]" || row[2] != later.Add(time.Hour).UnixNano() {
		t.Fatalf("touched row: %v", row)
	}
	data, _ := os.ReadFile(filepath.Join(snap, "read-cache", "decisions", "sessc.jsonl"))
	if !strings.Contains(string(data), `"reason": "file_modified"`) {
		t.Fatalf("decisions: %s", data)
	}
}

func TestPreReadBinaryWarning(t *testing.T) {
	snap, home := ptSandbox(t)
	pdf := filepath.Join(home, "doc.pdf")
	if err := os.WriteFile(pdf, make([]byte, 3*1024*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, native := prrRun(t, prrPayload("sessb", "tb", pdf, ""))
	want := `{"hookSpecificOutput": {"hookEventName": "PreToolUse", "additionalContext": "[Token Optimizer] doc.pdf is a .pdf file (3.0MB, ~7,500 estimated tokens). Extract text first (`
	if !native || !strings.HasPrefix(out, want) || !strings.HasSuffix(out, "\n") {
		t.Fatalf("binary: native=%v out=%q", native, out)
	}
	data, _ := os.ReadFile(filepath.Join(snap, "read-cache", "decisions", "sessb.jsonl"))
	if !strings.Contains(string(data), `"reason": "binary_ingestion_warning"`) || !strings.Contains(string(data), `"file_tokens_est": 7500`) {
		t.Fatalf("decisions: %s", data)
	}
	// A small binary has no finding: nothing printed, nothing decided.
	png := filepath.Join(home, "tiny.png")
	write(t, png, "x")
	if out, _, native := prrRun(t, prrPayload("sessb", "tb2", png, "")); !native || out != "" {
		t.Fatalf("tiny binary: native=%v out=%q", native, out)
	}
}

func TestPreReadGates(t *testing.T) {
	snap, home := ptSandbox(t)
	file := filepath.Join(home, "g.txt")
	write(t, file, "gate\n")
	// critical context pressure suppresses the hook with one stderr line
	qc := filepath.Join(home, ".claude", "token-optimizer")
	if err := os.MkdirAll(qc, 0o777); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(qc, "quality-cache-sessg.json"), `{"fill_pct": 95.5}`)
	out, errs, native := prrRun(t, prrPayload("sessg", "g1", file, ""))
	if !native || out != "" || errs != "[Token Optimizer] Suppressed read_cache (context pressure: critical)\n" {
		t.Fatalf("pressure: native=%v out=%q err=%q", native, out, errs)
	}
	if _, err := os.Stat(filepath.Join(snap, "session-store")); err == nil {
		t.Error("a suppressed call must not open the store")
	}
	write(t, filepath.Join(qc, "quality-cache-sessg.json"), `{"fill_pct": 80}`)
	if _, errs, native := prrRun(t, prrPayload("sessg", "g2", file, "")); !native || errs != "" {
		t.Fatalf("high pressure still runs: native=%v err=%q", native, errs)
	}
	// the opt-out writes nothing
	t.Setenv("TOKEN_OPTIMIZER_READ_CACHE", "0")
	before, _ := os.ReadDir(filepath.Join(snap, "session-store"))
	if _, _, native := prrRun(t, prrPayload("sessg2", "g3", file, "")); !native {
		t.Fatal("opt-out must be native")
	}
	after, _ := os.ReadDir(filepath.Join(snap, "session-store"))
	if len(after) != len(before) {
		t.Error("opted-out call touched the store dir")
	}
	// a config.json that turns the cache off
	t.Setenv("TOKEN_OPTIMIZER_READ_CACHE", "1")
	t.Setenv("TOKEN_OPTIMIZER_READ_CACHE", "")
	os.Unsetenv("TOKEN_OPTIMIZER_READ_CACHE")
	write(t, filepath.Join(snap, "config.json"), `{"read_cache_enabled": false}`)
	if _, _, native := prrRun(t, prrPayload("sessg3", "g4", file, "")); !native {
		t.Fatal("config opt-out must be native")
	}
	if _, err := os.Stat(filepath.Join(snap, "session-store", "sessg3.db")); err == nil {
		t.Error("config opt-out opened a store")
	}
	// mode=block hands an unchanged re-read to Python (the deny and its savings row)
	os.Remove(filepath.Join(snap, "config.json"))
	t.Setenv("TOKEN_OPTIMIZER_READ_CACHE_MODE", "block")
	if _, _, native := prrRun(t, prrPayload("sessg4", "g5", file, "")); !native {
		t.Fatal("first read in block mode must be native")
	}
	if _, _, native := prrRun(t, prrPayload("sessg4", "g6", file, "")); native || prrWhy != "mode_block" {
		t.Fatalf("block re-read: native=%v why=%q", native, prrWhy)
	}
}

func TestPreReadSummaryFallbacks(t *testing.T) {
	small := strings.Repeat("x = 1\n", 10)
	if s, ok := prrSummarize(`C:\p\a.py`, small, 0, 0, 20); !ok || s.reason != "below_min_tokens" || s.replacementType != "digest" || s.confidence != 0.18 || s.eligible {
		t.Errorf("below_min_tokens: %+v %v", s, ok)
	}
	if s, ok := prrSummarize(`C:\p\a.py`, small, 5, 0, 2000); !ok || s.reason != "partial_range_not_supported" || s.confidence != 0.12 {
		t.Errorf("partial: %+v %v", s, ok)
	}
	if s, ok := prrSummarize(`C:\p\a.ts`, " \n\t", 0, 0, 2000); !ok || s.reason != "empty_file" || s.confidence != 0.05 {
		t.Errorf("empty: %+v %v", s, ok)
	}
	var src strings.Builder
	for i := 0; i < 200; i++ {
		src.WriteString("def f" + strconv.Itoa(i) + "():\n    return " + strconv.Itoa(i) + "\n")
	}
	if _, ok := prrSummarize(`C:\p\a.py`, src.String(), 0, 0, 2000); ok {
		t.Error("a normal python file needs the parser")
	}
	if s, ok := prrSummarize(`C:\p\a.py`, strings.Repeat("def f():\n    return 1\n", 200), 0, 0, 2000); !ok || s.reason != "generated_like" || s.confidence != 0.16 {
		t.Errorf("repetitive python reads as generated: %+v %v", s, ok)
	}
	if s, ok := prrSummarize(`C:\p\a.js`, "// Code generated by x. DO NOT EDIT.\n"+strings.Repeat("var a = 1;\n", 300), 0, 0, 2000); !ok || s.reason != "generated_like" || s.confidence != 0.18 {
		t.Errorf("generated js: %+v %v", s, ok)
	}
	// the digest text and its fingerprint
	d := prrRenderDigest("a\n\n  b  \nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nm\nn\n", `C:\p\x.go`, 15)
	if !strings.HasPrefix(d, "digest fallback for x.go\nlines: 15\nhead:\n  - a\n  -   b\n  - c\n") || !strings.Contains(d, "\ntail:\n  - i\n") || !strings.HasSuffix(d, "  - n") {
		t.Errorf("digest: %q", d)
	}
	if got := prrRenderDigest("", `C:\p\x.go`, 0); got != "digest fallback for x.go\nlines: 0" {
		t.Errorf("empty digest: %q", got)
	}
}
