package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// prrCompactPayload is a Read payload with the transcript the compaction scan follows.
func prrCompactPayload(session, agent, tool, path, transcript string) string {
	extra := ""
	if agent != "" {
		extra = `,"agent_id":` + pyDumps(agent, true, false)
	}
	return `{"hook_event_name":"PreToolUse","tool_name":"Read","session_id":"` + session + `"` + extra +
		`,"tool_use_id":"` + tool + `","transcript_path":` + pyDumps(transcript, true, false) +
		`,"tool_input":{"file_path":` + pyDumps(path, true, false) + `}}`
}

func prrAppend(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func prrEpoch(t *testing.T, snap, sid string) int64 {
	t.Helper()
	row := prrStoreRow(t, snap, sid, "SELECT value FROM session_meta WHERE key = 'reset_epoch'")
	if row == nil {
		return 0
	}
	n, err := strconv.ParseInt(row[0].(string), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPreReadCompactionReset(t *testing.T) {
	snap, home := ptSandbox(t)
	file := filepath.Join(home, "notes.txt")
	write(t, file, "line one\nline two\n")
	real, _ := ptResolveExisting(file)
	transcript := filepath.Join(home, "session.jsonl")
	write(t, transcript, `{"type":"user","message":"hello"}`+"\n")
	read := func(tool string) {
		t.Helper()
		if _, _, native := prrRun(t, prrCompactPayload("sc1", "", tool, file, transcript)); !native {
			t.Fatalf("%s: handed off (%s)", tool, prrWhy)
		}
	}
	readCount := func() int64 {
		row := prrStoreRow(t, snap, "sc1", "SELECT read_count FROM file_reads WHERE file_path = ?", real)
		if row == nil {
			t.Fatal("no ledger row")
		}
		return row[0].(int64)
	}
	read("t1")
	read("t2")
	if n := readCount(); n != 2 || prrEpoch(t, snap, "sc1") != 0 {
		t.Fatalf("before any boundary: read_count %d epoch %d", n, prrEpoch(t, snap, "sc1"))
	}
	// State the reset must wipe: a served hint, a first-read marker, a baseline of another file.
	prrSeedHint(t, snap, "sc1", filepath.Join(home, "unrelated.txt"), ptNow()-30)
	s := newPtStore(snap, "sc1")
	db, err := s.connect()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO session_meta (key, value) VALUES ('shadow_fr:x', '{}')",
		"INSERT INTO session_meta (key, value) VALUES ('keep_me', 'yes')",
		"INSERT INTO cached_content (file_path, content, content_hash, cached_at) VALUES ('other', 'x', 'h', 1)",
	} {
		if _, err := db.exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.commit(); err != nil {
		t.Fatal(err)
	}
	s.close()

	// A compaction boundary: the ledger is empty again and the read is a first read.
	prrAppend(t, transcript, `{"type":"system","subtype":"compact_boundary","uuid":"b1"}`+"\n")
	read("t3")
	if n := readCount(); n != 1 || prrEpoch(t, snap, "sc1") != 1 {
		t.Fatalf("after the boundary: read_count %d epoch %d", n, prrEpoch(t, snap, "sc1"))
	}
	if rows := prrHintRows(t, snap, "sc1"); len(rows) != 0 {
		t.Fatalf("hint_serves survived the reset: %v", rows)
	}
	if row := prrStoreRow(t, snap, "sc1", "SELECT count(*) FROM session_meta WHERE key = 'shadow_fr:x'"); row[0] != int64(0) {
		t.Fatalf("shadow marker survived: %v", row)
	}
	if row := prrStoreRow(t, snap, "sc1", "SELECT value FROM session_meta WHERE key = 'keep_me'"); row == nil || row[0] != "yes" {
		t.Fatalf("unrelated meta lost: %v", row)
	}
	if row := prrStoreRow(t, snap, "sc1", "SELECT count(*) FROM cached_content WHERE file_path = 'other'"); row[0] != int64(0) {
		t.Fatalf("cached baseline survived: %v", row)
	}
	marker, err := os.ReadFile(filepath.Join(snap, "tool-archive", "sc1", "context_reset_at"))
	if err != nil {
		t.Fatalf("context reset marker: %v", err)
	}
	if f, err := strconv.ParseFloat(string(marker), 64); err != nil || f < 1e9 {
		t.Fatalf("marker %q", marker)
	}
	cursor := prrStoreRow(t, snap, "sc1", "SELECT value FROM session_meta WHERE key = 'compact_scan_cursor'")
	if cursor == nil || !strings.Contains(cursor[0].(string), `"seen": ["u:b1"]`) || !strings.HasPrefix(cursor[0].(string), `{"v": 2, "paths": {`) {
		t.Fatalf("cursor: %v", cursor)
	}

	// The same boundary seen again, and a plain row, are not a new compaction.
	read("t4")
	prrAppend(t, transcript, `{"type":"system","subtype":"compact_boundary","uuid":"b1"}`+"\n"+`{"type":"user"}`+"\n")
	read("t5")
	if n := readCount(); n != 3 || prrEpoch(t, snap, "sc1") != 1 {
		t.Fatalf("repeated boundary: read_count %d epoch %d", n, prrEpoch(t, snap, "sc1"))
	}
	// A new one is.
	prrAppend(t, transcript, `{"isCompactSummary":true,"type":"user","uuid":"b2"}`+"\n")
	read("t6")
	if n := readCount(); n != 1 || prrEpoch(t, snap, "sc1") != 2 {
		t.Fatalf("second boundary: read_count %d epoch %d", n, prrEpoch(t, snap, "sc1"))
	}
	// A boundary without a uuid is identified by a hash of its place and bytes.
	prrAppend(t, transcript, `{"type":"system","subtype":"microcompact_boundary"}`+"\n")
	read("t7")
	if n := readCount(); n != 1 || prrEpoch(t, snap, "sc1") != 3 {
		t.Fatalf("hashed boundary: read_count %d epoch %d", n, prrEpoch(t, snap, "sc1"))
	}
	cursor = prrStoreRow(t, snap, "sc1", "SELECT value FROM session_meta WHERE key = 'compact_scan_cursor'")
	if !strings.Contains(cursor[0].(string), `"u:b1", "u:b2", "h:`) {
		t.Fatalf("cursor ids: %v", cursor)
	}
	// Tool-use evictions count once per rise of their totals.
	cut := `{"type":"assistant","message":{"context_management":{"client_cut_tool_uses":2}}}` + "\n"
	prrAppend(t, transcript, cut)
	read("t8")
	if prrEpoch(t, snap, "sc1") != 4 {
		t.Fatalf("eviction: epoch %d", prrEpoch(t, snap, "sc1"))
	}
	prrAppend(t, transcript, cut)
	read("t9")
	if prrEpoch(t, snap, "sc1") != 4 {
		t.Fatalf("the same eviction totals again: epoch %d", prrEpoch(t, snap, "sc1"))
	}
	prrAppend(t, transcript, strings.Replace(cut, ":2}", ":3}", 1))
	read("t10")
	if prrEpoch(t, snap, "sc1") != 5 {
		t.Fatalf("a higher eviction total: epoch %d", prrEpoch(t, snap, "sc1"))
	}
	cursor = prrStoreRow(t, snap, "sc1", "SELECT value FROM session_meta WHERE key = 'compact_scan_cursor'")
	if !strings.Contains(cursor[0].(string), `"cm": {`) || !strings.Contains(cursor[0].(string), `[3, 0, 0]`) {
		t.Fatalf("cursor watermark: %v", cursor)
	}
}

func TestPreReadCompactionSubagent(t *testing.T) {
	snap, home := ptSandbox(t)
	file := filepath.Join(home, "notes.txt")
	write(t, file, "line one\nline two\n")
	real, _ := ptResolveExisting(file)
	transcript := filepath.Join(home, "agent.jsonl")
	write(t, transcript, `{"type":"user"}`+"\n")
	read := func(tool string) {
		t.Helper()
		if _, _, native := prrRun(t, prrCompactPayload("main1", "ag1", tool, file, transcript)); !native {
			t.Fatalf("%s: handed off (%s)", tool, prrWhy)
		}
	}
	read("t1")
	read("t2")
	prrSeedHint(t, snap, "ag1", filepath.Join(home, "unrelated.txt"), ptNow()-30)
	prrAppend(t, transcript, `{"type":"system","subtype":"compact_boundary","uuid":"a1"}`+"\n")
	read("t3")
	// Only the read ledger follows the compaction: the epoch moves, the hint and the marker stay as they were.
	if row := prrStoreRow(t, snap, "ag1", "SELECT read_count FROM file_reads WHERE file_path = ?", real); row == nil || row[0] != int64(1) {
		t.Fatalf("ledger row: %v", row)
	}
	if prrEpoch(t, snap, "ag1") != 1 {
		t.Fatalf("epoch %d", prrEpoch(t, snap, "ag1"))
	}
	if rows := prrHintRows(t, snap, "ag1"); len(rows) != 1 {
		t.Fatalf("a subagent reset dropped hint rows: %v", rows)
	}
	if _, err := os.Stat(filepath.Join(snap, "tool-archive", "ag1", "context_reset_at")); err == nil {
		t.Fatal("a subagent reset wrote the context reset marker")
	}
	if _, err := os.Stat(filepath.Join(snap, "tool-archive", "main1", "context_reset_at")); err == nil {
		t.Fatal("a subagent reset wrote the main session's marker")
	}
}

func TestPreReadCompactCursorShapes(t *testing.T) {
	dir := t.TempDir()
	tr := filepath.Join(dir, "t.jsonl")
	write(t, tr, "{}\n")
	// An unreadable cursor shape is not followed: the read goes to Python.
	for _, raw := range []string{`{"path": "x", "offset": 3}`, `{"v": 2, "paths": {"p": 1.5}}`, `{"v": 2, "paths": {"p": "7"}}`, `{"seen": "abc"}`} {
		if _, _, ok := prrScanCompaction(raw, true, tr); ok {
			t.Errorf("cursor %s was followed", raw)
		}
	}
	// What Python's load ignores: not an object, a null offset.
	for _, raw := range []string{`[1]`, `not json`, `{"paths": {"p": null}}`, ``} {
		if _, found, ok := prrScanCompaction(raw, true, tr); !ok || found {
			t.Errorf("cursor %q: found=%v ok=%v", raw, found, ok)
		}
	}
	// The eviction order: the oldest path drops first, after the 32nd.
	var b strings.Builder
	b.WriteString(`{"v": 2, "paths": {`)
	for i := 0; i < 32; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(`"p` + strconv.Itoa(i) + `": 1`)
	}
	b.WriteString(`}, "seen": []}`)
	cursor, found, ok := prrScanCompaction(b.String(), true, tr)
	if !ok || found || strings.Contains(cursor, `"p0"`) || !strings.Contains(cursor, `"p1": 1`) || !strings.Contains(cursor, `"p31": 1`) ||
		!strings.HasSuffix(cursor, `, "seen": []}`) {
		t.Fatalf("eviction: ok=%v found=%v %s", ok, found, cursor)
	}
}
