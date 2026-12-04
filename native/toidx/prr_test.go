package main

import (
	"bytes"
	"encoding/json"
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
	var py strings.Builder
	for i := 0; i < 800; i++ {
		py.WriteString("value_" + strconv.Itoa(i) + " = " + strconv.Itoa(i) + "  # padding padding padding\n")
	}
	write(t, bigPy, py.String())
	genPy := filepath.Join(home, "gen.py")
	write(t, genPy, strings.Repeat("value = 1  # padding padding padding\n", 800))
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
		{"missing file", prrPayload("s1", "t2", filepath.Join(home, "nope.txt"), ""), true}, // prr_gone.go
		{"missing file with a name the port does not spell", prrPayload("s1", "t2", filepath.Join(home, "no pe.txt"), ""), false},
		{"bad session id", prrPayload("bad id", "t2", small, ""), false},
		{"big python first read (skeleton)", prrPayload("s1", "t3", bigPy, ""), false},
		{"generated-looking python first read (no skeleton)", prrPayload("s1", "t3b", genPy, ""), true},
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
	// A touch without a change: the hash matches, the row refreshes.
	later := time.Now().Add(time.Hour)
	_ = os.Chtimes(file, later, later)
	if _, _, native := prrRun(t, prrPayload("sessc", "b", file, "")); !native {
		t.Fatalf("touched file: %s", prrWhy)
	}
	row := prrStoreRow(t, snap, "sessc", "SELECT read_count, ranges_seen, mtime_ns, content_hash FROM file_reads WHERE file_path = ?", real)
	if row[0] != int64(2) || row[1] != "[[0, 0]]" || row[2] != later.UnixNano() || row[3] != ptSHA256Hex("old\n") {
		t.Fatalf("touched row: %v", row)
	}
	// A changed file whose diff is no smaller than the file is let through (no delta); the cache follows.
	write(t, file, "new content\n")
	_ = os.Chtimes(file, later.Add(time.Hour), later.Add(time.Hour))
	if out, _, native := prrRun(t, prrPayload("sessc", "c", file, "")); !native || out != "" {
		t.Fatalf("changed file: native=%v out=%q why=%q", native, out, prrWhy)
	}
	row = prrStoreRow(t, snap, "sessc", "SELECT read_count, mtime_ns, content_hash, last_replacement_type FROM file_reads WHERE file_path = ?", real)
	if row[0] != int64(3) || row[1] != later.Add(time.Hour).UnixNano() || row[2] != ptSHA256Hex("new content\n") || row[3] != "" {
		t.Fatalf("changed row: %v", row)
	}
	if c := prrStoreRow(t, snap, "sessc", "SELECT content FROM cached_content WHERE file_path = ?", real); c == nil || c[0] != "new content\n" {
		t.Fatalf("cached content: %v", c)
	}
	data, _ := os.ReadFile(filepath.Join(snap, "read-cache", "decisions", "sessc.jsonl"))
	if !strings.Contains(string(data), `"reason": "file_modified"`) {
		t.Fatalf("decisions: %s", data)
	}
}

func TestPreReadDelta(t *testing.T) {
	snap, home := ptSandbox(t)
	rate := prrPricingSandbox(t, "opus")
	file := filepath.Join(home, "data.txt")
	var lines []string
	for i := 1; i <= 50; i++ {
		lines = append(lines, "line "+strconv.Itoa(i)+" of the file with some text")
	}
	write(t, file, strings.Join(lines, "\n")+"\n")
	real, _ := ptResolveExisting(file)
	if _, _, native := prrRun(t, prrPayload("sessx", "x1", file, "")); !native {
		t.Fatalf("first read: %s", prrWhy)
	}
	lines[24] = "line 25 changed"
	write(t, file, strings.Join(lines, "\n")+"\n")
	later := time.Now().Add(time.Hour)
	_ = os.Chtimes(file, later, later)
	out, _, native := prrRun(t, prrPayload("sessx", "x2", file, ""))
	wantCtx := "data.txt: 2 lines changed (+1/-1)\\n--- a/data.txt\\n+++ b/data.txt\\n@@ -24,3 +24,3 @@\\n line 24 of the file with some text\\n-line 25 of the file with some text\\n+line 25 changed\\n line 26 of the file with some text\\n"
	want := `{"hookSpecificOutput": {"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": "data.txt was edited; showing diff (+1/-1 lines) instead of full re-read. If the host refuses Edit because no full Read succeeded, read the file once more.", "additionalContext": "` + wantCtx + `"}}` + "\n"
	if !native || out != want {
		t.Fatalf("delta: native=%v why=%q\n got %q\nwant %q", native, prrWhy, out, want)
	}
	row := prrStoreRow(t, snap, "sessx", "SELECT read_count, ranges_seen, last_replacement_type, delta_debit_tokens, mtime_ns, content_hash, repeat_replacement_count FROM file_reads WHERE file_path = ?", real)
	newText := strings.Join(lines, "\n") + "\n"
	if row[0] != int64(2) || row[1] != "[[0, 0]]" || row[2] != "delta_served" || row[3].(int64) <= 0 || row[4] != later.UnixNano() || row[5] != ptSHA256Hex(newText) || row[6] != int64(0) {
		t.Fatalf("delta row: %v", row)
	}
	if c := prrStoreRow(t, snap, "sessx", "SELECT content FROM cached_content WHERE file_path = ?", real); c == nil || c[0] != newText {
		t.Fatalf("cached content after the delta: %v", c)
	}
	rows := prrSavingsRows(t, snap)
	debit := row[3].(int64)
	if len(rows) != 1 || rows[0][0] != "delta_read" || rows[0][1] != debit || rows[0][4] != "data.txt:+1/-1" || rows[0][2] != float64(debit)*rate/1_000_000 {
		t.Fatalf("savings rows: %v", rows)
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := db.queryRow("SELECT feature, command_pattern, tier, verified, quality_preserved, detail, original_tokens FROM compression_events")
	db.close()
	if err != nil || ev == nil || ev[0] != "delta_read" || ev[1] != "Read:data.txt" || ev[2] != "measured" || ev[3] != int64(1) || ev[4] != int64(1) || ev[5] != "+1/-1" {
		t.Fatalf("compression event: %v %v", ev, err)
	}
	data, _ := os.ReadFile(filepath.Join(snap, "read-cache", "decisions", "sessx.jsonl"))
	if !strings.Contains(string(data), `"reason": "delta_read_2"`) || !strings.Contains(string(data), `"replacement_type": "delta"`) ||
		!strings.Contains(string(data), `"reason_code": "delta_diff"`) {
		t.Fatalf("decisions: %s", data)
	}
	// The read that follows a delta reaches the host and reverses the credit.
	if out, _, native := prrRun(t, prrPayload("sessx", "x3", file, "")); !native || out != "" {
		t.Fatalf("read after a delta: native=%v out=%q why=%q", native, out, prrWhy)
	}
	rows = prrSavingsRows(t, snap)
	if len(rows) != 2 || rows[1][0] != "delta_read_reread" || rows[1][1] != debit || rows[1][4] != "data.txt: full reread after delta" {
		t.Fatalf("savings rows after the reread: %v", rows)
	}
	row = prrStoreRow(t, snap, "sessx", "SELECT read_count, last_replacement_type, delta_debit_tokens FROM file_reads WHERE file_path = ?", real)
	if row[0] != int64(3) || row[1] != "" || row[2] != int64(0) {
		t.Fatalf("row after the reread: %v", row)
	}
	db, err = pyConnect(filepath.Join(snap, "trends.db"), time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	ev, err = db.queryRow("SELECT feature, original_tokens, compressed_tokens, tier, detail FROM compression_events WHERE feature = 'delta_read_reread'")
	db.close()
	if err != nil || ev == nil || ev[1] != int64(0) || ev[2] != debit || ev[3] != "measured" || ev[4] != "full reread after delta" {
		t.Fatalf("debit event: %v %v", ev, err)
	}
	data, _ = os.ReadFile(filepath.Join(snap, "read-cache", "decisions", "sessx.jsonl"))
	if !strings.Contains(string(data), `"reason": "post_delta_reread"`) {
		t.Fatalf("decisions: %s", data)
	}
}

func TestPreReadUnifiedDiff(t *testing.T) {
	split := func(s string) []string { return prrSplitKeepEnds(s) }
	// difflib.unified_diff(["a\n","b\n","c\n","d\n"], ["a\n","c\n","d\n","e\n"], n=1)
	got := strings.Join(prrUnifiedDiff(split("a\nb\nc\nd\n"), split("a\nc\nd\ne\n"), "a/x", "b/x", 1), "")
	// the two-line equal run is not longer than twice the context, so it is one hunk
	want := "--- a/x\n+++ b/x\n@@ -1,4 +1,4 @@\n a\n-b\n c\n d\n+e\n"
	if got != want {
		t.Errorf("diff:\n got %q\nwant %q", got, want)
	}
	// a long equal run splits the hunks
	got = strings.Join(prrUnifiedDiff(split("1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"), split("X\n2\n3\n4\n5\n6\n7\n8\n9\nY\n"), "a/x", "b/x", 1), "")
	want = "--- a/x\n+++ b/x\n@@ -1,2 +1,2 @@\n-1\n+X\n 2\n@@ -9,2 +9,2 @@\n 9\n-10\n+Y\n"
	if got != want {
		t.Errorf("two hunks:\n got %q\nwant %q", got, want)
	}
	if got := prrUnifiedDiff(split("same\n"), split("same\n"), "a/x", "b/x", 1); len(got) != 0 {
		t.Errorf("identical: %q", got)
	}
	if got := strings.Join(prrUnifiedDiff(split(""), split("x\ny"), "a/x", "b/x", 1), ""); got != "--- a/x\n+++ b/x\n@@ -0,0 +1,2 @@\n+x\n+y" {
		t.Errorf("from empty: %q", got)
	}
	if got := prrSplitKeepEnds("a\r\nb\rc\x0bd e"); strings.Join(got, "|") != "a\r\n|b\r|c\x0b|d |e" {
		t.Errorf("splitlines: %q", got)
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
	// mode=block: an unchanged re-read is blocked; the savings row needs the
	// session's model, so without one (no transcript, no CLAUDE_MODEL) it is Python's
	os.Remove(filepath.Join(snap, "config.json"))
	t.Setenv("TOKEN_OPTIMIZER_READ_CACHE_MODE", "block")
	if _, _, native := prrRun(t, prrPayload("sessg4", "g5", file, "")); !native {
		t.Fatal("first read in block mode must be native")
	}
	// a file of 2 tokens saves nothing: no savings row, so no model is needed
	out, _, native = prrRun(t, prrPayload("sessg4", "g6", file, ""))
	if !native || !strings.Contains(out, `"permissionDecision": "deny"`) {
		t.Fatalf("tiny block re-read: native=%v out=%q why=%q", native, out, prrWhy)
	}
	bigger := filepath.Join(home, "bigger.txt")
	write(t, bigger, strings.Repeat("z", 6600))
	if _, _, native := prrRun(t, prrPayload("sessg5", "g7", bigger, "")); !native {
		t.Fatal("first read in block mode must be native")
	}
	if _, _, native := prrRun(t, prrPayload("sessg5", "g8", bigger, "")); native || prrWhy != "savings_model" {
		t.Fatalf("block re-read without a model: native=%v why=%q", native, prrWhy)
	}
}

// prrPricingSandbox lets the savings rows price: the plugin root of the repo
// and a model for the session.
func prrPricingSandbox(t *testing.T, model string) float64 {
	t.Helper()
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	old := ptPluginRoot
	ptPluginRoot = root
	t.Cleanup(func() { ptPluginRoot = old })
	t.Setenv("CLAUDE_MODEL", model)
	t.Setenv("ANTHROPIC_MODEL", "")
	t.Setenv("TOKEN_OPTIMIZER_PRICES_FILE", "")
	t.Setenv("TOKEN_OPTIMIZER_PRICING_AS_OF", "")
	t.Setenv("TOKEN_OPTIMIZER_BUNDLED_PRICES", "")
	doc, ok := loadJSONObject(filepath.Join(root, "skills", "token-optimizer", "pricing", "prices.json"), 2<<20)
	if !ok {
		t.Fatal("prices.json")
	}
	card := doc["anthropic"].(map[string]any)[model].(map[string]any)
	return pyFloatOf(card["input"].(json.Number))
}

func prrSavingsRows(t *testing.T, snap string) [][]any {
	t.Helper()
	db, ok := pyConnectRO(filepath.Join(snap, "trends.db"), time.Second)
	if !ok {
		return nil
	}
	defer db.close()
	rows, err := db.query("SELECT event_type, tokens_saved, cost_saved_usd, session_id, detail, model, unjoinable, origin FROM savings_events ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestPreReadStructureDeny(t *testing.T) {
	snap, home := ptSandbox(t)
	rate := prrPricingSandbox(t, "opus")
	file := filepath.Join(home, "tiny.md")
	write(t, file, "# Title\n\n"+strings.Repeat("body text line\n", 60)+"\n## Next\n\nmore\n")
	if _, _, native := prrRun(t, prrPayload("sessd", "d1", file, "")); !native {
		t.Fatalf("first read: %s", prrWhy)
	}
	out, errs, native := prrRun(t, prrPayload("sessd", "d2", file, ""))
	if !native || errs != "" {
		t.Fatalf("re-read: native=%v err=%q why=%s", native, errs, prrWhy)
	}
	wantHead := `{"hookSpecificOutput": {"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": "tiny.md is unchanged and already in context; using outline view.", "additionalContext": "[Token Optimizer] tiny.md is unchanged (already read this session).\nUsing outline view (~`
	if !strings.HasPrefix(out, wantHead) || !strings.Contains(out, `tokens saved).\nYou can still Edit this file directly, or Read a specific range (offset/limit) for full content.\n\nMarkdown outline for tiny.md (67 lines):\nTitle\n  Next"}}`) {
		t.Fatalf("deny output: %q", out)
	}
	rows := prrSavingsRows(t, snap)
	if len(rows) != 1 || rows[0][0] != "structure_map" || rows[0][3] != "sessd" || rows[0][4] != "tiny.md:outline:repeat=1" || rows[0][5] != "opus" ||
		rows[0][6] != int64(1) /* a short opaque id cannot be joined */ || rows[0][7] != "local" || rows[0][2] != float64(rows[0][1].(int64))*rate/1_000_000 {
		t.Fatalf("savings rows: %v", rows)
	}
	real, _ := ptResolveExisting(file)
	row := prrStoreRow(t, snap, "sessd", "SELECT read_count, last_replacement_type, repeat_replacement_count, last_structure_reason, last_structure_confidence FROM file_reads WHERE file_path = ?", real)
	if row[0] != int64(2) || row[1] != "outline" || row[2] != int64(1) || row[3] != "ok" || row[4] != 0.9 {
		t.Fatalf("ledger row: %v", row)
	}
	// the same map twice: a short reason, no context, 10 tokens
	out, _, native = prrRun(t, prrPayload("sessd", "d3", file, ""))
	if !native || !strings.Contains(out, `"permissionDecisionReason": "[Token Optimizer] tiny.md is unchanged, already in context, and was already summarized in this session. You can still Edit this file or Read a specific range."}}`) ||
		strings.Contains(out, "additionalContext") {
		t.Fatalf("second deny: native=%v %q", native, out)
	}
	if rows = prrSavingsRows(t, snap); len(rows) != 2 || rows[1][4] != "tiny.md:outline:repeat=2" {
		t.Fatalf("savings rows after the second deny: %v", rows)
	}
	data, _ := os.ReadFile(filepath.Join(snap, "read-cache", "decisions", "sessd.jsonl"))
	if !strings.Contains(string(data), `"reason_code": "structure_map_repeat_1"`) || !strings.Contains(string(data), `"actual_substitution": true`) ||
		!strings.Contains(string(data), `"reason_code": "structure_map_repeat_2"`) {
		t.Fatalf("decisions: %s", data)
	}
	fd, _ := os.ReadFile(filepath.Join(snap, "diagnostics", "structure_funnel.jsonl"))
	if !strings.Contains(string(fd), `"exit_reason":"structure_eligible","mode":"soft_block","output_emitted":true,"event_written":true`) {
		t.Fatalf("funnel: %s", fd)
	}
	// without a priced model the same re-read is Python's
	t.Setenv("CLAUDE_MODEL", "")
	if _, _, native = prrRun(t, prrPayload("sessd", "d4", file, "")); native || prrWhy != "savings_model" {
		t.Fatalf("no model: native=%v why=%q", native, prrWhy)
	}
}

func TestPreReadContextIgnoreAndBlock(t *testing.T) {
	snap, home := ptSandbox(t)
	prrPricingSandbox(t, "sonnet")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o777); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, ".claude", ".contextignore"), "# comment\n*.secret\n")
	secret := filepath.Join(home, "keys.secret")
	write(t, secret, strings.Repeat("x", 3300))
	out, _, native := prrRun(t, prrPayload("sessi", "i1", secret, ""))
	if !native || out != `{"hookSpecificOutput": {"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": "Blocked by .contextignore: keys.secret"}}`+"\n" {
		t.Fatalf("contextignore: native=%v out=%q why=%s", native, out, prrWhy)
	}
	rows := prrSavingsRows(t, snap)
	if len(rows) != 1 || rows[0][0] != "contextignore_block" || rows[0][1] != int64(1000) || rows[0][4] != "keys.secret" || rows[0][5] != "sonnet" {
		t.Fatalf("contextignore savings: %v", rows)
	}
	if _, err := os.Stat(filepath.Join(snap, "session-store", "sessi.db")); err == nil {
		t.Error("a contextignore deny must not open the store")
	}
	// mode=block: the second read of an unsupported file is blocked
	t.Setenv("TOKEN_OPTIMIZER_READ_CACHE_MODE", "block")
	plain := filepath.Join(home, "plain.txt")
	write(t, plain, strings.Repeat("y", 6600))
	if _, _, native := prrRun(t, prrPayload("sessb", "b1", plain, "")); !native {
		t.Fatalf("first read: %s", prrWhy)
	}
	out, _, native = prrRun(t, prrPayload("sessb", "b2", plain, ""))
	if !native || out != `{"hookSpecificOutput": {"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": "plain.txt is unchanged and already in context; redundant reread blocked. You can still Edit this file or Read a specific range."}}`+"\n" {
		t.Fatalf("block: native=%v out=%q why=%s", native, out, prrWhy)
	}
	rows = prrSavingsRows(t, snap)
	if len(rows) != 2 || rows[1][0] != "redundant_block" || rows[1][1] != int64(1990) || rows[1][4] != "plain.txt:redundant_read_2" {
		t.Fatalf("block savings: %v", rows)
	}
}

// prrSum is prrSummarize for a source whose size is its own length.
func prrSum(path, src string, offset, limit, tokens int64) (*prrSummary, bool) {
	return prrSummarize(path, src, offset, limit, tokens, int64(len(src)))
}

func TestPreReadNonCodeSummaries(t *testing.T) {
	check := func(path, src, wantType, wantText string, conf float64) {
		t.Helper()
		s, ok := prrSum(path, src, 0, 0, 100)
		if !ok || !s.eligible || s.reason != "ok" || s.replacementType != wantType || s.text != wantText || s.confidence != conf {
			t.Errorf("%s: %+v %v\nwant %q", path, s, ok, wantText)
		}
	}
	check(`C:\p\x.md`, "# Title\nintro\n## Section A\n### Sub\n#### Deep\n##### Too deep\n", "outline",
		"Markdown outline for x.md (7 lines):\nTitle\n  Section A\n    Sub\n      Deep", 0.90)
	check(`C:\p\x.json`, `{"a": 1, "b": {"c": "x", "d": [1,2]}, "e": [3], "s": "`+strings.Repeat("y", 50)+`", "f": 2.50, "g": null, "h": true}`,
		"key_tree", "JSON structure for x.json:\na: 1\nb: object(2 keys)\n  c: \"x\"\n  d: array(2)\ne: array(1)\ns: string(50ch)\nf: 2.5\ng: null\nh: true", 0.92)
	check(`C:\p\x.yaml`, "name: demo\njobs:\n  build:\n    steps:\n      - run: x\nlist:\n  - a: 1\n", "key_tree",
		"YAML key tree for x.yaml (8 lines):\nname\njobs\n  build\n    steps\nlist\n  a", 0.85)
	check(`C:\p\x.toml`, "title = \"x\"\n[tool]\nname = \"y\"\n[tool.sub]\n", "section_list",
		"TOML structure for x.toml (5 lines):\nSections:\n  [tool]\n  [tool.sub]\nTop-level keys:\n  title\n  name", 0.88)
	for _, c := range []struct{ path, src, reason string }{
		{`C:\p\x.md`, "just prose\n", "no_headings"},
		{`C:\p\x.json`, "{not json", "parse_error"},
		{`C:\p\x.json`, "42", "no_keys"},
		{`C:\p\x.json`, strings.Repeat(" ", 120*1024) + "{}", "too_large_to_parse"},
		{`C:\p\x.yml`, "# only a comment\n", "no_keys"},
		{`C:\p\x.toml`, "# nothing\n", "no_structure"},
	} {
		if s, ok := prrSum(c.path, c.src, 0, 0, 100); !ok || s.eligible || s.reason != c.reason || s.replacementType != "digest" {
			t.Errorf("%s %q: %+v %v, want %s", c.path, c.src, s, ok, c.reason)
		}
	}
	// a JSON document nested deeper than the parser follows goes to Python
	if _, ok := prrSum(`C:\p\x.json`, strings.Repeat("[", 500)+strings.Repeat("]", 500), 0, 0, 100); ok {
		t.Error("deeply nested JSON must be handed off")
	}
	// many headings: truncated at 20
	var md strings.Builder
	for i := 0; i < 30; i++ {
		md.WriteString("# H" + strconv.Itoa(i) + "\n")
	}
	if s, ok := prrSum(`C:\p\x.md`, md.String(), 0, 0, 100); !ok || !strings.HasSuffix(s.text, "H19\n... (truncated at 20 headings)") {
		t.Errorf("truncated outline: %+v", s)
	}
}

func TestPreReadShadowFirstRead(t *testing.T) {
	snap, home := ptSandbox(t)
	var md strings.Builder
	for i := 0; i < 60; i++ {
		md.WriteString("## Section " + strconv.Itoa(i) + "\n" + strings.Repeat("some prose to fill the section out ", 8) + "\n\n")
	}
	file := filepath.Join(home, "guide.md")
	write(t, file, md.String())
	real, _ := ptResolveExisting(file)
	if out, errs, native := prrRun(t, prrPayload("sesss", "ts1", file, "")); !native || out != "" || errs != "" {
		t.Fatalf("shadow first read: native=%v out=%q err=%q why=%s", native, out, errs, prrWhy)
	}
	row := prrStoreRow(t, snap, "sesss", "SELECT value FROM session_meta WHERE key = ?", "shadow_fr:"+real)
	if row == nil || !strings.HasPrefix(row[0].(string), `{"ts": `) || !strings.Contains(row[0].(string), `"lang": "markdown", "band": "16-64KB", "ratio": 0.`) ||
		!strings.HasSuffix(row[0].(string), `, "resolved": 0}`) {
		t.Fatalf("marker: %v", row)
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := db.queryRow("SELECT feature, command_pattern, tier, verified, quality_preserved, detail, session_id FROM compression_events")
	db.close()
	if err != nil || ev == nil || ev[0] != "first_read_skeleton" || ev[1] != "markdown" || ev[2] != "opportunity" || ev[3] != int64(0) || ev[4] != int64(1) ||
		!strings.HasPrefix(ev[5].(string), "shadow size_bytes=") || ev[6] != "sesss" {
		t.Fatalf("compression event: %v %v", ev, err)
	}
	pe, err := os.ReadFile(filepath.Join(snap, "diagnostics", "periphery_exposures.jsonl"))
	if err != nil || !strings.Contains(string(pe), `"arm":"no_map"`) || !strings.Contains(string(pe), `"language":"markdown","band":"16-64KB"`) {
		t.Fatalf("periphery control row: %q %v", pe, err)
	}
	to := prrStoreRow(t, snap, "sesss", "SELECT tool_use_id, tool_name, tool_type, source_file_path, language, archived_from, truncated, index_truncated FROM tool_outputs")
	if to == nil || !strings.HasPrefix(to[0].(string), "fr_shadow_") || to[1] != "Read" || to[2] != "read" || to[3] != real || to[4] != "markdown" ||
		to[5] != "first_read_skeleton" || to[6] != nil || to[7] != int64(0) {
		t.Fatalf("tool_outputs row: %v", to)
	}
	// The decision of the read itself is still a plain first read.
	data, _ := os.ReadFile(filepath.Join(snap, "read-cache", "decisions", "sesss.jsonl"))
	if !strings.Contains(string(data), `"reason": "first_read"`) {
		t.Fatalf("decisions: %s", data)
	}
}

func TestPreReadSummaryFallbacks(t *testing.T) {
	small := strings.Repeat("x = 1\n", 10)
	if s, ok := prrSum(`C:\p\a.py`, small, 0, 0, 20); !ok || s.reason != "below_min_tokens" || s.replacementType != "digest" || s.confidence != 0.18 || s.eligible {
		t.Errorf("below_min_tokens: %+v %v", s, ok)
	}
	if s, ok := prrSum(`C:\p\a.py`, small, 5, 0, 2000); !ok || s.reason != "partial_range_not_supported" || s.confidence != 0.12 {
		t.Errorf("partial: %+v %v", s, ok)
	}
	if s, ok := prrSum(`C:\p\a.ts`, " \n\t", 0, 0, 2000); !ok || s.reason != "empty_file" || s.confidence != 0.05 {
		t.Errorf("empty: %+v %v", s, ok)
	}
	var src strings.Builder
	for i := 0; i < 200; i++ {
		src.WriteString("def f" + strconv.Itoa(i) + "():\n    return " + strconv.Itoa(i) + "\n")
	}
	if _, ok := prrSum(`C:\p\a.py`, src.String(), 0, 0, 2000); ok {
		t.Error("a normal python file needs the parser")
	}
	if s, ok := prrSum(`C:\p\a.py`, strings.Repeat("def f():\n    return 1\n", 200), 0, 0, 2000); !ok || s.reason != "generated_like" || s.confidence != 0.16 {
		t.Errorf("repetitive python reads as generated: %+v %v", s, ok)
	}
	if s, ok := prrSum(`C:\p\a.js`, "// Code generated by x. DO NOT EDIT.\n"+strings.Repeat("var a = 1;\n", 300), 0, 0, 2000); !ok || s.reason != "generated_like" || s.confidence != 0.18 {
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
