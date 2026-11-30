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

// Expectations traced by hand through archive_result's MCP branch,
// mcp_archive_tripwire and refetch_fingerprint.

func TestPtMCPHelpers(t *testing.T) {
	for _, c := range []struct {
		name, pat string
		want      bool
	}{{"mcp__claude-in-chrome__read_page", "mcp__*chrome*__*", true}, {"mcp__x__take_screenshot", "mcp__*__*screenshot*", true},
		{"mcp__srv__tool", "mcp__*__*snapshot*", false}, {"mcp__computer_use__click", "mcp__*computer?use*__*", true}} {
		if got := ptGlobMatch(c.name, c.pat); got != c.want {
			t.Errorf("%s ~ %s: %v", c.name, c.pat, got)
		}
	}
	if fp := ptToolFingerprint("mcp__a__b", map[string]any{"b": json.Number("1"), "a": "x"}); len(fp) != 16 ||
		fp != ptToolFingerprint("mcp__a__b", map[string]any{"a": "x", "b": json.Number("1")}) {
		t.Errorf("fingerprint %q", fp)
	}
	for text, want := range map[string]string{`{"a": 1}`: "json", "a/b\nc/d\ne/f\ng/h\ni/j\nk/l\n": "paths",
		"h1\n---\nr1\nr2\nr3\nr4\n": "table", "plain words\nmore": "text", "{not json": "text"} {
		if got, ok := ptDetectOutputType(text); !ok || got != want {
			t.Errorf("%q: %q", text, got)
		}
	}
	if !ptMCPRegex() {
		t.Fatal("regexps")
	}
	var b strings.Builder
	b.WriteString("# Title\n")
	for i := range 300 {
		fmt.Fprintf(&b, "\"key_%d\": %d,\n", i%5, i)
	}
	text := b.String()
	p, ok := ptStructuredPreview(text)
	if !ok || !strings.HasPrefix(p, "# Title\n\"key_0\"") || !strings.Contains(p, "\n\n[Outline]\n# Title\nkey_0\nkey_1\nkey_2\nkey_3\nkey_4\n\n[... middle omitted ...]\n\n") ||
		pyStrLen(p) > 3500+50 {
		t.Errorf("preview %.200q ... %d chars", p, pyStrLen(p))
	}
	if iso := ptPyFromTimestampISO(0.5); !strings.HasSuffix(iso, ".500000") {
		t.Errorf("fromtimestamp %q", iso)
	}
}

func TestPtMCPRun(t *testing.T) {
	snap, _ := ptSandbox(t)
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot, ptRawPayload = "", nil }()
	var b strings.Builder
	for i := range 200 {
		fmt.Fprintf(&b, "{\"id\": %d, \"title\": \"Issue number %d\", \"state\": \"open\"}\n", i, i)
	}
	body := b.String()
	call := func(tool, tuid string) string {
		payload, _ := json.Marshal(map[string]any{"tool_name": tool, "session_id": "s7", "tool_use_id": tuid,
			"tool_input": map[string]any{"q": 1}, "tool_response": []any{map[string]any{"type": "text", "text": body}}})
		in, _ := ptParsePayload(payload)
		ptRawPayload = payload
		p := ptPlanPostTool(in, time.Now())
		if p == nil {
			t.Fatalf("%s not native", tool)
		}
		var out, errb bytes.Buffer
		p.execute(&out, &errb)
		return out.String()
	}
	s := call("mcp__srv__list", "toolu_m1")
	if !strings.HasPrefix(s, `{"hookSpecificOutput": {"hookEventName": "PostToolUse", "updatedMCPToolOutput": "{\"id\": 0`) ||
		!strings.Contains(s, "Do NOT call mcp__srv__list again") || !strings.Contains(s, "measure.py expand toolu_m1") {
		t.Fatalf("envelope %.300q", s)
	}
	entry, _ := os.ReadFile(filepath.Join(snap, "tool-archive", "s7", "toolu_m1.json"))
	if !bytes.Contains(entry, []byte(`"args_hash": "`+ptToolFingerprint("mcp__srv__list", map[string]any{"q": json.Number("1")})+`"`)) {
		t.Errorf("args_hash: %.200s", entry)
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	if row, _ := db.queryRow("SELECT event_type, session_id FROM savings_events"); row == nil || row[0] != "tool_archive" {
		t.Errorf("savings %v", row)
	}
	if row, _ := db.queryRow("SELECT tool, session, archive_id FROM mcp_archive_net_observations"); row == nil || row[2] != "toolu_m1" {
		t.Errorf("observation %v", row)
	}
	// 20 mature replacements that saved nothing: the tripwire demotes the tool.
	for i := range 20 {
		if _, err := db.exec("INSERT INTO mcp_archive_net_observations VALUES (?,?,?,?,?)", "mcp__srv__old", "s7",
			fmt.Sprintf("toolu_o%d", i), ptNow()-1000-float64(i), int64(0)); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.commit()
	db.close()
	t.Setenv("TOKEN_OPTIMIZER_MCP_ARCHIVE_TRIPWIRE", "active")
	if s := call("mcp__srv__old", "toolu_m2"); s != "" {
		t.Errorf("demoted tool still replaced: %.100q", s)
	}
	if _, err := os.Stat(filepath.Join(snap, "tool-archive", "s7", "toolu_m2.json")); err == nil {
		t.Error("a demoted tool is not archived")
	}
	db, _ = pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	defer db.close()
	if row, _ := db.queryRow("SELECT samples, archived FROM mcp_archive_net_demotions WHERE tool='mcp__srv__old'"); row == nil || row[0] != int64(20) {
		t.Errorf("demotion %v", row)
	}
	// Built-in exemption: archived, full result served.
	if s := call("mcp__context7__query-docs", "toolu_m3"); s != "" {
		t.Errorf("exempt tool replaced: %.100q", s)
	}
	entry, _ = os.ReadFile(filepath.Join(snap, "tool-archive", "s7", "toolu_m3.json"))
	if !bytes.Contains(entry, []byte(`"args_hash": null`)) {
		t.Errorf("exempt args_hash: %.200s", entry)
	}
	// tool_input null: no tool_outputs row (Python's .get raises in its try), still replaced.
	payload, _ := json.Marshal(map[string]any{"tool_name": "mcp__srv__tool", "session_id": "s7", "tool_use_id": "toolu_m5",
		"tool_input": nil, "tool_response": []any{map[string]any{"type": "text", "text": body}}})
	in, _ := ptParsePayload(payload)
	ptRawPayload = payload
	if p := ptPlanPostTool(in, time.Now()); p == nil {
		t.Error("null tool_input: not native")
	}
	// Live-state tool: no fingerprint, snapshot wording.
	if s := call("mcp__claude-in-chrome__read_page", "toolu_m4"); !strings.Contains(s, "This is a snapshot of that moment") {
		t.Errorf("live state: %.300q", s)
	}
}
