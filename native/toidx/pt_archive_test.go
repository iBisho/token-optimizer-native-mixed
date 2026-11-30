package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPtSafeArchiveKey(t *testing.T) {
	if ptSafeArchiveKey("toolu_01AbC-9") != "toolu_01AbC-9" {
		t.Error("plain id")
	}
	for _, id := range []string{"a/b", "x y", "a.b", strings.Repeat("a", 129), "é"} {
		if k := ptSafeArchiveKey(id); !strings.HasPrefix(k, "h") || len(k) != 25 {
			t.Errorf("%q -> %q", id, k)
		}
	}
	if ptSafeArchiveKey(strings.Repeat("a", 128)) != strings.Repeat("a", 128) {
		t.Error("128 chars stay")
	}
}

func TestPtStructureLanguage(t *testing.T) {
	cases := map[string]string{"/a/b.py": "python", "/a/B.TSX": "typescript", "/a/.py": "unknown",
		"/a/README.md": "markdown", "/a/x.yml": "yaml", "/a/Makefile": "unknown", "/a/x.tar.json": "json"}
	for p, want := range cases {
		if got, ok := ptStructureLanguage(p); !ok || got != want {
			t.Errorf("%s: %s %v want %s", p, got, ok, want)
		}
	}
	if _, ok := ptStructureLanguage("/a/x."); ok {
		t.Error("trailing dot must be refused")
	}
}

func TestPtPreviewSlice(t *testing.T) {
	s := strings.Repeat("a", 1499) + "é" + "tail"
	got, ok := ptPreviewSlice(s)
	if !ok || got != strings.Repeat("a", 1499) {
		t.Errorf("combining mark at the cut: %d chars %v", pyStrLen(got), ok)
	}
	short := "short"
	if got, ok := ptPreviewSlice(short); !ok || got != short {
		t.Error("short text")
	}
	flag := strings.Repeat("b", 1499) + "\U0001F1EB\U0001F1F7"
	if got, ok := ptPreviewSlice(flag); !ok || got != strings.Repeat("b", 1499) {
		t.Errorf("half flag: %d", pyStrLen(got))
	}
}

func TestPtBoundIndex(t *testing.T) {
	if s, n := ptBoundIndex("abc"); s != "abc" || n != 0 {
		t.Error("small")
	}
	big := strings.Repeat("é", 200_000) // 400 000 bytes
	s, n := ptBoundIndex(big)
	if n != 1 || !strings.Contains(s, ptIndexMarker) || len(s) > ptIndexMaxBytes {
		t.Errorf("big: %d bytes, flag %d", len(s), n)
	}
}

func TestPtLeaseCycle(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".locks", "s.lease")
	a := newPtLease(p, 0.075, false)
	if !a.acquire() {
		t.Fatal("first acquire")
	}
	b := newPtLease(p, 0, false)
	if b.acquire() {
		t.Fatal("held lease taken")
	}
	a.release()
	raw, err := os.ReadFile(p)
	if err != nil || !bytes.Contains(raw, []byte(`"released":1`)) {
		t.Fatalf("released marker: %s %v", raw, err)
	}
	if _, err := os.Stat(a.owner); !os.IsNotExist(err) {
		t.Error("candidate link left behind")
	}
	time.Sleep(10 * time.Millisecond)
	c := newPtLease(p, 0, false)
	if !c.acquire() {
		t.Fatal("released lease not reclaimed")
	}
	c.release()
	left, _ := filepath.Glob(filepath.Join(dir, ".locks", "*"))
	if len(left) != 1 {
		t.Errorf("lock dir: %v", left)
	}
}

func TestPtArchiveRun(t *testing.T) {
	snap, _ := ptSandbox(t)
	text := strings.Repeat("line of output\n", 400)
	payload := `{"tool_name":"Read","session_id":"s1","tool_use_id":"toolu_x","tool_input":{"file_path":"/src/app.py"},"tool_response":"` +
		strings.ReplaceAll(text, "\n", `\n`) + `"}`
	in, ok := ptParsePayload([]byte(payload))
	if !ok {
		t.Fatal("parse")
	}
	p := ptPlanPostTool(in, time.Now())
	if p == nil {
		t.Fatal("not native")
	}
	var out, errb bytes.Buffer
	p.execute(&out, &errb)
	if out.Len() != 0 {
		t.Fatalf("stdout %q", out.String())
	}
	dir := filepath.Join(snap, "tool-archive", "s1")
	entry, err := os.ReadFile(filepath.Join(dir, "toolu_x.json"))
	if err != nil || !strings.HasPrefix(string(entry), `{"tool_name": "Read", "tool_use_id": "toolu_x", "args_hash": null, "chars": 6000, "original_chars": 6000, "tokens_est": 1818, "truncated": false, "timestamp": "`) ||
		!strings.HasSuffix(string(entry), `"archived_from": "PostToolUse", "response": "`+strings.ReplaceAll(text, "\n", `\n`)+`"}`) {
		t.Fatalf("entry %.300s %v", entry, err)
	}
	man, err := os.ReadFile(filepath.Join(dir, "manifest.jsonl"))
	nl := "\n"
	if runtime.GOOS == "windows" {
		nl = "\r\n"
	}
	if err != nil || !strings.HasSuffix(string(man), `"archived_from": "PostToolUse"}`+nl) || strings.Count(string(man), "\n") != 1 {
		t.Fatalf("manifest %q %v", man, err)
	}
	for _, f := range []string{filepath.Join(dir, ".active"), filepath.Join(snap, ".archive-cleanup.last"),
		filepath.Join(snap, "tool-archive", ".locks", "s1.lease"), filepath.Join(snap, ".archive-cleanup.lease")} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	s := newPtStore(snap, "s1")
	defer s.close()
	db, err := s.connect()
	if err != nil {
		t.Fatal(err)
	}
	row, err := db.queryRow("SELECT tool_use_id, tool_type, command_or_path, output_chars, output_tokens_est, source_file_path, language, archived_from, truncated, index_truncated, length(compressed_preview) FROM tool_outputs")
	if err != nil || row == nil {
		t.Fatalf("tool_outputs: %v %v", row, err)
	}
	want := []any{"toolu_x", "read", "/src/app.py", int64(6000), int64(1818), "/src/app.py", "python", "PostToolUse", int64(0), int64(0), int64(1500)}
	for i := range want {
		if row[i] != want[i] {
			t.Errorf("column %d = %v, want %v", i, row[i], want[i])
		}
	}
}
