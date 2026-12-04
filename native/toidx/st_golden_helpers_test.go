package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHkRelClocks(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	pre := []any{
		pyObj{{"path", "snap/tool-archive/s/manifest.jsonl"}, {"kind", "file"}, {"text", `{"timestamp": "<isonow-30>"}` + "\n"}},
		pyObj{{"path", "snap/tool-archive/s/context_reset_at"}, {"kind", "file"}, {"text", "<epochnow-10>"}},
		pyObj{{"path", "snap/x"}, {"kind", "dir"}},
		pyObj{{"path", "m"}, {"kind", "file"}, {"text", `["<isonowZ-5>", "<isonownaive-7>"]`}},
	}
	hkRelClocks(pre, now)
	text := func(i int) string { v, _ := pyObjGet(pre[i].(pyObj), "text"); s, _ := v.(string); return s }
	if got, want := text(0), `{"timestamp": "`+rdPyISOUTC(now.Add(-30*time.Second))+`"}`+"\n"; got != want {
		t.Errorf("iso: %q want %q", got, want)
	}
	if got := text(1); got != "1799999990.0" {
		t.Errorf("epoch: %q", got)
	}
	if got, want := text(3), `["2027-01-15T07:59:55Z", "2027-01-15T07:59:53"]`; got != want {
		t.Errorf("forms: %q want %q", got, want)
	}
}

func TestStDumpStateMasks(t *testing.T) {
	home := t.TempDir()
	hex64 := strings.Repeat("a", 64)
	write := func(rel, content string) {
		p := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	write("snap/kw2-ended-"+hex64, "1796119200.1234567")
	write("snap/kw2-ends/kw2-ended-"+hex64+".0123456789abcdef", "1796119200.5")
	write(".claude/token-optimizer/hook-status.json",
		"{\r\n  \"stop_flush\": {\"at\": \"x\", \"result\": \"skipped\"},\r\n  \"stop_payload\": {\"at\": \"2026-12-01T10:00:00+00:00\", \"result\": \"stdin fields: 2; session_id=yes; transcript_path=no\"}\r\n}")
	state := stDumpState(t, home)
	filesV, _ := pyObjGet(state, "files")
	got := pyDumps(filesV, true, false)
	want := `[[".claude/token-optimizer/hook-status.json", "{\n  \"stop_payload\": {\n    \"at\": \"<iso>\",\n    \"result\": \"stdin fields: 2; session_id=yes; transcript_path=no\"\n  }\n}"], ` +
		`["snap/kw2-ended-<id><id>", "<ts>"], ["snap/kw2-ends/kw2-ended-<id><id>.<id>", "<ts>"]]`
	if got != want {
		t.Errorf("files:\n got %s\nwant %s", got, want)
	}
}
