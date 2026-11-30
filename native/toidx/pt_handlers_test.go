package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

func TestPySplitlines(t *testing.T) {
	got := pySplitlines("a\r\nb\rc\n\nd\u0085e\n")
	want := []string{"a", "b", "c", "", "d", "e"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
	if len(pySplitlines("")) != 0 {
		t.Fatal("empty")
	}
}

func TestPtClassifyTool(t *testing.T) {
	re := ptIntelRegex()
	if re == nil {
		t.Fatal("intel regexps refused")
	}
	cases := [][3]string{
		{"Bash", "docker ps", "bash_infra"}, {"Bash", "git push origin main", "bash_git"},
		{"Bash", "npm install x", "bash_install"}, {"Bash", "ls -la", "bash_other"},
		{"mcp__a__b", "", "mcp"}, {"WebFetch", "", "web"}, {"Foo", "", "other"},
		{"Edit", "", "edit"}, {"Grep", "", "read"}, {"Agent", "", "agent"}, {"PowerShell", "docker ps", "other"},
	}
	for _, c := range cases {
		if got := ptClassifyTool(re, c[0], c[1]); got != c[2] {
			t.Errorf("classify(%q,%q) = %s, want %s", c[0], c[1], got, c[2])
		}
	}
}

func TestPtSummarize(t *testing.T) {
	re := ptIntelRegex()
	out := "line1\nerror: bad /src/app.py\n"
	got := ptSummarize(re, "Bash", out)
	want := fmt.Sprintf("Bash: 2 lines, %d chars\nFiles: /src/app.py\nERR: unknown in /src/app.py", pyStrLen(out))
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if got := ptSummarize(re, "my tool!", "Traceback (most recent call last)\n"); got != "mytool: 1 lines, 34 chars\nERR: unknown" {
		t.Fatalf("got %q", got)
	}
}

func TestPtExtractDecisions(t *testing.T) {
	re := ptIntelRegex()
	text := "We decided to use ncruces because it avoids cgo entirely. The weather is nice today and nothing else.\n"
	got, redacts, ok := ptExtractDecisions(re, text)
	if !ok || !redacts || !reflect.DeepEqual(got, []string{"We decided to use ncruces because it avoids cgo entirely"}) {
		t.Fatalf("got %q %v %v", got, redacts, ok)
	}
	if got, redacts, ok := ptExtractDecisions(re, "nothing to see here, only plain words without any choices at all"); !ok || redacts || got != nil {
		t.Fatalf("no-decision text: %q %v %v", got, redacts, ok)
	}
}

func TestPtResponseText(t *testing.T) {
	read := map[string]any{"type": "text", "file": map[string]any{"filePath": "/a", "numLines": json.Number("2")}}
	if got := ptResponseText(read); got != `{"file": {"filePath": "/a", "numLines": 2}, "type": "text"}` {
		t.Errorf("read: %s", got)
	}
	if got := ptResponseText(map[string]any{"stdout": "x", "stderr": "", "interrupted": false}); got != "stdout:\nx" {
		t.Errorf("bash: %q", got)
	}
	if got := ptResponseText([]any{"a", nil, json.Number("1.50"), true}); got != "a\n1.5\nTrue" {
		t.Errorf("list: %q", got)
	}
	if got := ptResponseText(map[string]any{"content": []any{map[string]any{"type": "text", "text": "hi"}}}); got != "hi" {
		t.Errorf("mcp: %q", got)
	}
}

func TestPtContainsMedia(t *testing.T) {
	if !ptContainsMedia([]any{map[string]any{"type": "image"}}) {
		t.Error("image block")
	}
	if ptContainsMedia(map[string]any{"content": []any{map[string]any{"type": []any{}}, map[string]any{"type": "image"}}}) {
		t.Error("unhashable type must make Python's check False")
	}
	if !ptContainsMedia(map[string]any{"content": []any{map[string]any{"resource": map[string]any{"blob": "x", "mimeType": "image/png"}}}}) {
		t.Error("blob resource")
	}
	if ptContainsMedia("image") {
		t.Error("str")
	}
}

func TestPtQualityMarkerName(t *testing.T) {
	cases := []struct {
		in   map[string]any
		want string
	}{
		{map[string]any{"transcript_path": "/x/abc-123.jsonl"}, ".quality-cache-throttle-abc-123"},
		{map[string]any{"session_id": "ab$cd"}, ".quality-cache-throttle-unknown"},
		{map[string]any{"session_id": "sess-123456"}, ".quality-cache-throttle-sess-123456"},
		{map[string]any{"session_id": json.Number("5")}, ".quality-cache-throttle"},
		{map[string]any{}, ".quality-cache-throttle"},
		{map[string]any{"transcript_path": "/x/a b.é.jsonl"}, ".quality-cache-throttle-a_b__"},
	}
	for _, c := range cases {
		got, ok := ptQualityMarkerName(c.in)
		if !ok || got != c.want {
			t.Errorf("%v: got %q %v want %q", c.in, got, ok, c.want)
		}
	}
}

func TestPtIntelRun(t *testing.T) {
	snap := t.TempDir()
	in := map[string]any{"session_id": "s-1", "tool_name": "Edit", "tool_response": "ok"}
	job, ok := ptIntelPlan(in)
	if !ok || job == nil || job.bucket != "edit" || job.redacts {
		t.Fatalf("plan: %+v %v", job, ok)
	}
	job.run(&ptRun{snap: snap})
	s := newPtStore(snap, "s-1")
	defer s.close()
	db, err := s.connect()
	if err != nil {
		t.Fatal(err)
	}
	row, err := db.queryRow("SELECT tool_name, tool_bucket, has_error FROM activity_log")
	if err != nil || row == nil || row[0] != "Edit" || row[1] != "edit" || row[2] != int64(0) {
		t.Fatalf("row %v %v", row, err)
	}
	if _, ok := ptIntelPlan(map[string]any{"session_id": "bad id"}); ok {
		t.Fatal("invalid sid must hand off")
	}
	if job, ok := ptIntelPlan(map[string]any{"session_id": ""}); !ok || job != nil {
		t.Fatal("empty sid is a no-op")
	}
}
