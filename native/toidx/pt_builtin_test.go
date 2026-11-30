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

// Expectations traced by hand through builtin_tool_compress and archive_verify.

func TestPtBuiltinCompressors(t *testing.T) {
	b, vis := ptBuiltinRegex(), ptVisRegex()
	if b == nil {
		t.Fatal("regexps refused")
	}
	var lines []string
	for f := range 10 {
		for k := range 3 {
			lines = append(lines, fmt.Sprintf("src/module_%02d/file.py:%d:    value = compute_something(argument_%d) %s", f, k+1, k, strings.Repeat("x", 300)))
		}
	}
	text := strings.Join(lines, "\n")
	got, ok := ptCompressGrepContent(b, vis, text, 10, nil)
	if !ok || !strings.HasPrefix(got, "[Grep results: 30 matches across 10 files (all file:line locations preserved; long lines trimmed).]\nsrc/module_00/file.py (3):\n  1:    value") ||
		!strings.Contains(got, "... [trimmed, +") {
		t.Errorf("content: %.300q", got)
	}
	if g, _ := ptCompressGrepContent(b, vis, text, 1, nil); g != "" {
		t.Error("single-file search passes through")
	}
	var counts []string
	for i := range 300 {
		counts = append(counts, fmt.Sprintf("src/pkg_%d/deeply/nested/module_name_%03d.py:%d", i%3, i, i%7+1))
	}
	if g, ok := ptCompressGrepCount(b, strings.Join(counts, "\n")); !ok || !strings.HasPrefix(g, "[Grep counts: ") {
		t.Errorf("count: %.200q", g)
	}
	var paths []string
	for i := range 200 {
		paths = append(paths, fmt.Sprintf("/repo/src/components/feature_%d/Component%03d.tsx", i%4, i))
	}
	out := ptCompressGlobPaths(paths, nil, false, "Glob")
	if len(out) != 5 || out[0] != "[Glob: 200 files across 4 dirs; all paths preserved]" || !strings.HasPrefix(out[1], "/repo/src/components/feature_0/ Component000.tsx, Component004.tsx") {
		t.Errorf("glob: %q", out[:min(2, len(out))])
	}
	for _, c := range []struct{ in, prefix, base string }{{`a\b\c.txt`, `a\b\`, "c.txt"}, {"/x", "/", "x"}, {"x", "", "x"}} {
		if p, bs, ok := ptSplitDirBase(c.in); !ok || p != c.prefix || bs != c.base {
			t.Errorf("%q: %q %q", c.in, p, bs)
		}
	}
	if _, _, ok := ptSplitDirBase("a/"); ok {
		t.Error("trailing slash")
	}
	if ptVerdictFor(500, false, 5000, 450) != "pointer" || ptVerdictFor(4600, false, 5000, 400) != "full" || ptVerdictFor(3000, false, 5000, 400) != "" {
		t.Error("verdict_for")
	}
}

// The shapes of hook_equivalence.builtin_payloads: native, replaced or not.
func TestPtBuiltinScenarios(t *testing.T) {
	ptSandbox(t)
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot, ptRawPayload = "", nil }()
	var counts, names, single []string
	for i := range 300 {
		counts = append(counts, fmt.Sprintf("src/pkg_%d/deeply/nested/module_name_%03d.py:%d", i%3, i, i%7+1))
	}
	for i := range 200 {
		names = append(names, fmt.Sprintf("/repo/src/components/feature_%d/Component%03d.tsx", i%4, i))
	}
	for i := range 80 {
		single = append(single, fmt.Sprintf("src/only/file.py:%d:    value = compute_something(argument_%d)%s", i, i, strings.Repeat(" pad", 10)))
	}
	nameList := make([]any, len(names))
	for i, n := range names {
		nameList[i] = n
	}
	glob := map[string]any{"filenames": nameList, "durationMs": 12, "numFiles": 200, "truncated": false}
	cases := []struct {
		name, tool string
		resp       map[string]any
		ti         map[string]any
		replaced   bool
	}{
		{"count", "Grep", map[string]any{"mode": "count", "numFiles": 300, "filenames": []any{}, "content": strings.Join(counts, "\n"), "numMatches": 1200}, nil, false}, // the emit gate: missing_hidden_count
		{"files", "Grep", map[string]any{"mode": "files_with_matches", "filenames": nameList, "numFiles": 200}, nil, true},
		{"single", "Grep", map[string]any{"mode": "content", "numFiles": 1, "filenames": []any{}, "content": strings.Join(single, "\n")}, nil, false},
		{"-C", "Grep", map[string]any{"mode": "count", "numFiles": 300, "filenames": []any{}, "content": strings.Join(counts, "\n")}, map[string]any{"-C": 2}, false},
		{"glob", "Glob", glob, nil, true},
		{"glob total", "Glob", map[string]any{"filenames": nameList, "durationMs": 12, "numFiles": 200, "truncated": true, "totalMatches": 500}, nil, true},
	}
	for i, c := range cases {
		ti := map[string]any{"pattern": "x"}
		for k, v := range c.ti {
			ti[k] = v
		}
		payload, _ := json.Marshal(map[string]any{"tool_name": c.tool, "session_id": "s6", "tool_use_id": fmt.Sprintf("toolu_s%d", i),
			"tool_input": ti, "tool_response": c.resp})
		in, _ := ptParsePayload(payload)
		ptRawPayload = payload
		p := ptPlanPostTool(in, time.Now())
		if p == nil {
			t.Errorf("%s: not native", c.name)
			continue
		}
		var out, errb bytes.Buffer
		p.execute(&out, &errb)
		if (out.Len() > 0) != c.replaced {
			t.Errorf("%s: replaced %v: %.200q", c.name, out.Len() > 0, out.String())
		}
	}
}

func TestPtBuiltinGrepRun(t *testing.T) {
	snap, _ := ptSandbox(t)
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot, ptRawPayload = "", nil }()
	transcript := filepath.Join(t.TempDir(), "t.jsonl")
	var lines []string
	for f := range 30 {
		for k := range 2 {
			lines = append(lines, fmt.Sprintf("src/components/very_long_directory_name/module_%02d/file_with_a_long_name.py:%d:    value = compute_something(argument_%d)", f, k+1, k))
		}
	}
	content := strings.Join(lines, "\n")
	call := func(tuid string) string {
		payload, _ := json.Marshal(map[string]any{"tool_name": "Grep", "session_id": "s5", "tool_use_id": tuid, "transcript_path": transcript,
			"tool_input": map[string]any{"pattern": "compute", "output_mode": "content"},
			"tool_response": map[string]any{"mode": "content", "numFiles": 30, "filenames": []any{}, "content": content,
				"numLines": 60, "numMatches": 60}})
		// json.Marshal sorts map keys: tool_response keys come out in sorted order.
		in, ok := ptParsePayload(payload)
		if !ok {
			t.Fatal("parse")
		}
		ptRawPayload = payload
		p := ptPlanPostTool(in, time.Now())
		if p == nil {
			t.Fatal("not native")
		}
		var out, errb bytes.Buffer
		p.execute(&out, &errb)
		return out.String()
	}
	s := call("toolu_g1")
	if !strings.HasPrefix(s, `{"hookSpecificOutput": {"hookEventName": "PostToolUse", "updatedToolOutput": {"content": "[Grep results: 60 matches across 30 files`) ||
		!strings.Contains(s, `"filenames": [], "mode": "content", "numFiles": 30, "numLines": 60, "numMatches": 60}}}`) ||
		!strings.Contains(s, "measure.py expand toolu_g1") {
		t.Fatalf("envelope %.400q", s)
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	row, err := db.queryRow("SELECT event_type, session_id, detail FROM savings_events")
	if err != nil || row == nil || row[0] != "builtin_grep" || row[1] != "s5" || !strings.HasPrefix(row[2].(string), "replaced Grep (7,139 chars -> ") {
		t.Errorf("savings %v %v", row, err)
	}
	row, err = db.queryRow("SELECT tool_use_id, tool_name, verdict, event_id FROM archive_verifications")
	if err != nil || row == nil || row[0] != "toolu_g1" || row[1] != "Grep" || row[2] != nil || row[3] != int64(1) {
		t.Errorf("verification %v %v", row, err)
	}
	db.close()
	// The host kept the full result: the next call judges it "full" and disables replacements.
	rec, _ := json.Marshal(map[string]any{"message": map[string]any{"content": []any{map[string]any{"type": "tool_result",
		"tool_use_id": "toolu_g1", "content": content}}}})
	if err := os.WriteFile(transcript, append(rec, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if s := call("toolu_g2"); s != "" {
		t.Errorf("rejected session still replaced: %.200q", s)
	}
	if !isFileFollow(filepath.Join(snap, "tool-archive", "s5", ".builtin_compress_disabled")) {
		t.Error("marker")
	}
	db, _ = pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	defer db.close()
	if row, _ := db.queryRow("SELECT verdict FROM archive_verifications WHERE tool_use_id='toolu_g1'"); row == nil || row[0] != "full" {
		t.Errorf("verdict %v", row)
	}
	if s := call("toolu_g3"); s != "" {
		t.Error("marker disables")
	}
}
