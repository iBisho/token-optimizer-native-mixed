package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func nowForTest() time.Time { return time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC) }

func TestPcKindOf(t *testing.T) {
	cases := []struct {
		rel  string
		args []string
		want string
	}{
		{pcMeasureRel, []string{"compact-capture", "--trigger", "auto", "--quiet"}, "capture"},
		{pcMeasureRel, []string{"compact-capture", "--trigger", "stop-failure", "--quiet"}, "capture"},
		{pcMeasureRel, []string{"compact-capture", "--trigger", "stop", "--quiet"}, ""},
		{pcMeasureRel, []string{"compact-capture", "--trigger", "auto"}, ""},
		{pcMeasureRel, []string{"dynamic-compact-instructions", "--quiet"}, "dynamic"},
		{pcMeasureRel, []string{"dynamic-compact-instructions"}, ""},
		{pcMeasureRel, []string{"quality-cache", "--force", "--quiet"}, "post"},
		{pcMeasureRel, []string{"quality-cache", "--throttle-only"}, ""},
		{pcReadCacheRel, []string{"--clear", "--quiet"}, "clear"},
		{pcReadCacheRel, []string{"--quiet"}, ""},
		{"hooks/other.py", []string{"--clear", "--quiet"}, ""},
	}
	for _, c := range cases {
		if got := pcKindOf(c.rel, c.args); got != c.want {
			t.Errorf("%s %v: %q, want %q", c.rel, c.args, got, c.want)
		}
		if got := pcEligible(c.rel, c.args); got != (c.want != "") {
			t.Errorf("%s %v: eligible %v", c.rel, c.args, got)
		}
		if c.want != "" {
			if got := pcKindOfArgs(c.args); got != c.want {
				t.Errorf("pcKindOfArgs %v: %q", c.args, got)
			}
		}
	}
}

func TestPcPins(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pcExtraPins {
		blob, ok := cachedBlobID(filepath.Join(root, filepath.FromSlash(p.rel)))
		if !ok || blob != p.blob {
			t.Errorf("%s: blob %s, pinned %s: re-check native/toidx/pc_post.go against it, then update the pin", p.rel, blob, p.blob)
		}
	}
}

// pcTestSnap points the snapshot dir at a temp directory.
func pcTestSnap(t *testing.T) string {
	t.Helper()
	snap := t.TempDir()
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	for _, k := range []string{"CLAUDE_CODE_REMOTE", "CLAUDE_CODE_REMOTE_SESSION_ID", "TOKEN_OPTIMIZER_REMOTE_HOST",
		"CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE", "TOKEN_OPTIMIZER_CLOUD_KIT_VERSION", "CLAUDE_CODE_CONTAINER_ID"} {
		t.Setenv(k, "")
	}
	return snap
}

func TestPcClear(t *testing.T) {
	snap := pcTestSnap(t)
	const sid = "pc-clear-1"
	s := newPtStore(snap, sid)
	db, err := s.connect()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.exec("INSERT INTO file_reads (file_path, mtime_ns, size_bytes, last_access) VALUES ('a.go', 1, 2, 3.0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.exec("INSERT INTO cached_content (file_path, content, content_hash, cached_at) VALUES ('a.go', 'x', 'h', 1.0)"); err != nil {
		t.Fatal(err)
	}
	if err := db.commit(); err != nil {
		t.Fatal(err)
	}
	s.close()
	cacheDir := filepath.Join(snap, "read-cache")
	if err := os.MkdirAll(filepath.Join(cacheDir, "decisions"), 0o777); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(cacheDir, sid+".json")
	log := filepath.Join(cacheDir, "decisions", sid+".jsonl")
	other := filepath.Join(cacheDir, "other.json")
	for _, p := range []string{legacy, log, other} {
		if err := os.WriteFile(p, []byte("{}"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	for round := 0; round < 2; round++ { // the second run clears nothing and bumps the epoch again
		if !pcNativeTo("clear", []byte(`{"session_id":"`+sid+`","hook_event_name":"PreCompact"}`), "", hookPlan{}, nowForTest(), nil, nil) {
			t.Fatalf("round %d handed off: %s", round, ptHandOffReason("?"))
		}
	}
	s = newPtStore(snap, sid)
	defer s.close()
	db, err = s.connect()
	if err != nil {
		t.Fatal(err)
	}
	if row, _ := db.queryRow("SELECT COUNT(*) FROM file_reads"); row == nil || row[0].(int64) != 0 {
		t.Errorf("file_reads not cleared: %v", row)
	}
	if row, _ := db.queryRow("SELECT COUNT(*) FROM cached_content"); row == nil || row[0].(int64) != 1 {
		t.Errorf("--clear must keep cached_content: %v", row)
	}
	if v, _, _ := s.getMeta("reset_epoch"); v != "2" {
		t.Errorf("reset_epoch %v", v)
	}
	for _, p := range []string{legacy, log} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s not removed", p)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("another session's cache was removed: %v", err)
	}
}

func TestPcClearHandOffs(t *testing.T) {
	pcTestSnap(t)
	for name, payload := range map[string]string{
		"no session":      `{}`,
		"all":             `{"session_id":"all"}`,
		"odd id":          `{"session_id":"bad id/x"}`,
		"list session":    `{"session_id":["a"]}`,
		"not an object":   `[1]`,
	} {
		ptWhy = ""
		if pcNativeTo("clear", []byte(payload), "", hookPlan{}, nowForTest(), nil, nil) {
			t.Errorf("%s answered natively", name)
		}
		if ptWhy == "" {
			t.Errorf("%s: no reason noted", name)
		}
	}
	// agent_id wins over session_id, and a falsy agent_id does not
	if sid, ok := pcSessionOf(map[string]any{"agent_id": "ag", "session_id": "s"}); !ok || sid != "ag" {
		t.Errorf("agent_id: %q %v", sid, ok)
	}
	if sid, ok := pcSessionOf(map[string]any{"agent_id": "", "session_id": " s \n"}); !ok || sid != "s" {
		t.Errorf("session_id: %q %v", sid, ok)
	}
}
