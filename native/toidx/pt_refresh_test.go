package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPtDeltaEligible(t *testing.T) {
	for p, want := range map[string]bool{"/a/x.py": true, "/a/Makefile": true, "/a/.env.local": false, "/a/x.bin": false,
		"/a/X.YAML": true, "/a/.gitignore": true, "/a/noext": false} {
		if ptDeltaEligible(p) != want {
			t.Errorf("%s: want %v", p, want)
		}
	}
	if ptTokensFromBytes(0) != 0 || ptTokensFromBytes(10) != 4 {
		t.Error("estimate_tokens_from_bytes")
	}
	if v, d, ok := ptFlagValue(" Off "); !ok || !d || v {
		t.Error("off")
	}
	if _, d, ok := ptFlagValue("maybe"); !ok || d {
		t.Error("unrecognized")
	}
}

func TestPtRefreshRun(t *testing.T) {
	snap, home := ptSandbox(t)
	t.Setenv("TOKEN_OPTIMIZER_READ_CACHE_DELTA", "")
	os.Unsetenv("TOKEN_OPTIMIZER_READ_CACHE_DELTA") // "" would switch delta mode off
	file := filepath.Join(home, "r.py")
	write(t, file, "a = 1\r\nb = 2\n")
	real, ok := ptResolveExisting(file)
	if !ok {
		t.Fatal("resolve")
	}
	s := newPtStore(snap, "s7")
	db, err := s.connect()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.exec("INSERT INTO file_reads (file_path, mtime_ns, size_bytes, ranges_seen, tokens_est, read_count, content_hash, last_access, last_replacement_type, delta_debit_tokens) VALUES (?, 1, 1, '[[1,2]]', 1, 3, 'old', 1.0, 'outline', 9)", real); err != nil {
		t.Fatal(err)
	}
	if _, err := db.exec("INSERT INTO cached_content VALUES (?, 'old', 'old', 1.0)", real); err != nil {
		t.Fatal(err)
	}
	if err := db.commit(); err != nil {
		t.Fatal(err)
	}
	s.close()
	payload := `{"tool_name":"Edit","session_id":"s7","tool_input":{"file_path":"` + strings.ReplaceAll(file, `\`, `\\`) + `"}}`
	in, _ := ptParsePayload([]byte(payload))
	p := ptPlanPostTool(in, time.Now())
	if p == nil {
		t.Fatal("not native")
	}
	var out, errb bytes.Buffer
	p.execute(&out, &errb)
	s = newPtStore(snap, "s7")
	defer s.close()
	db, err = s.connect()
	if err != nil {
		t.Fatal(err)
	}
	row, err := db.queryRowMap("SELECT * FROM file_reads WHERE file_path = ?", real)
	if err != nil || row == nil {
		t.Fatalf("row %v %v", row, err)
	}
	wantHash := ptSHA256Hex("a = 1\nb = 2\n")
	checks := map[string]any{"size_bytes": int64(13), "ranges_seen": "[]", "tokens_est": int64(4), "read_count": int64(3),
		"content_hash": wantHash, "last_replacement_type": "", "delta_debit_tokens": int64(0), "last_structure_confidence": 0.0}
	for k, want := range checks {
		if row[k] != want {
			t.Errorf("%s = %#v, want %#v", k, row[k], want)
		}
	}
	cached, err := db.queryRowMap("SELECT content, content_hash FROM cached_content WHERE file_path = ?", real)
	if err != nil || cached == nil || cached["content"] != "a = 1\nb = 2\n" || cached["content_hash"] != wantHash {
		t.Errorf("cached %v %v", cached, err)
	}
}
