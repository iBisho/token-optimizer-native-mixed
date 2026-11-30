package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A harmless-prefix chain around git log goes through hook_try_pipe_compress.
func TestPtPipeCompressRun(t *testing.T) {
	snap, _ := ptSandbox(t)
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot, ptRawPayload = "", nil }()
	payload, _ := json.Marshal(map[string]any{"tool_name": "Bash", "session_id": "s8", "tool_use_id": "toolu_p1",
		"tool_input":    map[string]any{"command": "cd /repo && git log -60"},
		"tool_response": map[string]any{"stdout": gtGitLog(60, false), "stderr": "", "interrupted": false, "isImage": false}})
	in, _ := ptParsePayload(payload)
	ptRawPayload = payload
	p := ptPlanPostTool(in, time.Now())
	if p == nil {
		t.Fatal("not native")
	}
	var out, errb bytes.Buffer
	p.execute(&out, &errb)
	if s := out.String(); !strings.Contains(s, "[git log: 60 commits") || !strings.Contains(s, "measure.py expand ") {
		t.Fatalf("envelope %.300q", s)
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	if row, _ := db.queryRow("SELECT gate, reason, pattern FROM bash_coverage"); row == nil || row[0] != "compressed" || row[1] != "pipe_compress" || row[2] != "git_log" {
		t.Errorf("coverage %v", row)
	}
	if row, _ := db.queryRow("SELECT feature, command_pattern FROM compression_events"); row == nil || row[0] != "pipe_compress" || row[1] != "cd /repo && git log -60" {
		t.Errorf("event %v", row)
	}
	// A warning on stderr: compress_pipe declines, the not_read_only row stands.
	payload, _ = json.Marshal(map[string]any{"tool_name": "Bash", "session_id": "s9", "tool_use_id": "toolu_p2",
		"tool_input":    map[string]any{"command": "cd /repo && git log -60"},
		"tool_response": map[string]any{"stdout": gtGitLog(60, false), "stderr": "warning: x", "interrupted": false, "isImage": false}})
	in, _ = ptParsePayload(payload)
	ptRawPayload = payload
	if p := ptPlanPostTool(in, time.Now()); p == nil {
		t.Fatal("stderr case not native")
	} else {
		var o, e bytes.Buffer
		p.execute(&o, &e)
		if o.Len() != 0 {
			t.Errorf("stderr case emitted %.100q", o.String())
		}
	}
}
