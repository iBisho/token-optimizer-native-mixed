package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPtParseUnrangedCat(t *testing.T) {
	dir := t.TempDir()
	for cmd, want := range map[string]bool{"cat a.py": true, "cd sub && cat a.py": true, "cat -- a.py": true,
		"cat a.py b.py": false, "cat -n a.py": false, "cat *.py": false, "cat a.py | head": false, "cat /dev/null": false,
		"echo x; cat a.py": false, "cat": false} {
		p, found, ok := ptParseUnrangedCat(cmd, dir)
		if !ok || found != want {
			t.Errorf("%q: %q %v %v", cmd, p, found, ok)
		}
	}
	if p, _, _ := ptParseUnrangedCat("cd sub && cat a.py", dir); p != filepath.Join(dir, "sub", "a.py") {
		t.Errorf("cd: %q", p)
	}
}

func TestPtCatRereadRun(t *testing.T) {
	snap, _ := ptSandbox(t)
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot, ptRawPayload = "", nil }()
	dir := t.TempDir()
	if r, ok := ptResolveExisting(dir); ok {
		dir = r
	}
	var b strings.Builder
	for i := range 40 {
		fmt.Fprintf(&b, "def f%d():\n    return %d\n", i, i)
	}
	content := b.String()
	file := filepath.Join(dir, "mod.py")
	transcript := filepath.Join(dir, "t.jsonl")
	if os.WriteFile(file, []byte(content), 0o600) != nil || os.WriteFile(transcript, []byte("{\"type\": \"user\"}\n"), 0o600) != nil {
		t.Fatal("write")
	}
	call := func(tuid string) (*ptPlanned, string) {
		payload, _ := json.Marshal(map[string]any{"tool_name": "Bash", "session_id": "s10", "tool_use_id": tuid, "cwd": dir,
			"transcript_path": transcript, "tool_input": map[string]any{"command": "cat mod.py"},
			"tool_response": map[string]any{"stdout": content, "stderr": "", "interrupted": false, "isImage": false}})
		in, _ := ptParsePayload(payload)
		ptRawPayload = payload
		p := ptPlanPostTool(in, time.Now())
		if p == nil {
			return nil, ""
		}
		var out, errb bytes.Buffer
		p.execute(&out, &errb)
		return p, out.String()
	}
	if p, s := call("toolu_c1"); p == nil || s != "" {
		t.Fatalf("first cat: native %v, out %.100q", p != nil, s)
	}
	p, s := call("toolu_c2")
	if p == nil || !strings.Contains(s, "[Token Optimizer: mod.py (80 lines, lines 1-80, ") || !strings.Contains(s, "measure.py expand ") {
		t.Fatalf("second cat: %.300q", s)
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := db.query("SELECT gate, reason, pattern FROM bash_coverage ORDER BY id")
	db.close()
	if len(rows) != 2 || rows[0][1] != "cat_file_read" || rows[1][0] != "compressed" || rows[1][1] != "bash_reread_unchanged" || rows[1][2] != "cat" {
		t.Errorf("coverage %v", rows)
	}
	// A compaction boundary in the transcript: the context reset is not ported.
	f, _ := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("{\"type\": \"system\", \"subtype\": \"compact_boundary\", \"uuid\": \"u1\"}\n")
	f.Close()
	if p, _ := call("toolu_c3"); p != nil {
		t.Error("compaction boundary must hand off")
	}
}
