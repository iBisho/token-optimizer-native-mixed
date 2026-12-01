package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ptQTestEnv() *ptQEnv {
	return &ptQEnv{lookup: func(string) (string, bool) { return "", false }}
}

func TestPtQualityUniversalLines(t *testing.T) {
	got := ptQUniversalLines([]byte("a\r\nb\rc\nd"))
	var s []string
	for _, l := range got {
		s = append(s, string(l))
	}
	if strings.Join(s, "|") != "a\n|b\n|c\n|d" {
		t.Errorf("lines: %q", s)
	}
}

func TestPtQualityExtractSessionState(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "t.jsonl")
	lines := []string{
		`{"type":"user","uuid":"u1","message":{"content":"Please port the quality tick. You must keep output identical. Is it done?"}}`,
		`{"type":"assistant","uuid":"a1","message":{"content":[{"type":"text","text":"I decided to use Go because it is faster. Error: build failed."},` +
			`{"type":"tool_use","id":"tu1","name":"Edit","input":{"file_path":"C:/x/docs/plans/p.md","offset":10,"limit":5}},` +
			`{"type":"tool_use","id":"tu2","name":"Read","input":{"file_path":"C:/x/a.go"}},` +
			`{"type":"tool_use","id":"tu3","name":"Agent","input":{"subagent_type":"Explore","description":"look around"}},` +
			`{"type":"tool_use","id":"tu4","name":"TodoWrite","input":{"todos":[{"content":"port it","status":"in_progress"},{"content":"test it","status":"pending"}]}}]}}`,
		`{"type":"user","uuid":"u2","message":{"content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok","is_error":false},{"type":"text","text":"thanks, now fix the failure?"}]}}`,
		`{"type":"assistant","uuid":"a2","message":{"content":[{"type":"text","text":"I switched to a fix instead."}]}}`,
		`{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"text","text":"ignored"}]}}`,
		`[1,2,3]`,
		`garbage`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, ok := ptQTry(func() pyObj {
		s, _ := ptQTestEnv().extractSessionState(p)
		return s
	})
	if !ok || st == nil {
		t.Fatal("handed off or none")
	}
	get := func(k string) string { return pyDumps(ptQGet(st, k, nil), true, false) }
	for k, want := range map[string]string{
		"active_files":   `[["C:/x/docs/plans/p.md", "modified", "line 10-15"]]`,
		"recent_reads":   `["C:/x/a.go"]`,
		"decisions":      `["I decided to use Go because it is faster", "I switched to a fix instead"]`,
		"open_questions": `["Please port the quality tick. You must keep output identical. Is it done?", "thanks, now fix the failure?"]`,
		"agent_state":    `[["Explore", "look around"]]`,
		"error_context":  `[["I decided to use Go because it is faster. Error: build failed.", "I switched to a fix instead."]]`,
		"todos":          `[["port it", "in_progress"], ["test it", "pending"]]`,
		"active_plan":    `"C:/x/docs/plans/p.md"`,
		"current_step":   `{"last_user": "thanks, now fix the failure?", "last_assistant": "I switched to a fix instead."}`,
	} {
		if got := get(k); got != want {
			t.Errorf("%s:\n got %s\nwant %s", k, got, want)
		}
	}
	ts := ptQGet(st, "task_state", nil).(pyObj)
	if s := pyDumps(ptQGet(ts, "objective", nil), true, false); !strings.Contains(s, `"id": "u1"`) {
		t.Errorf("objective: %s", s)
	}
	if s := pyDumps(ptQGet(ts, "current_direction", nil), true, false); !strings.Contains(s, `"id": "u2"`) {
		t.Errorf("direction: %s", s)
	}
	if s := pyDumps(ptQGet(ts, "next_action", nil), true, false); !strings.Contains(s, `"text": "port it"`) {
		t.Errorf("next_action: %s", s)
	}
}

func TestPtQualityExtractHandsOff(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "t.jsonl")
	// An Edit whose input is not a dict crashes Python: hand off.
	body := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t","name":"Edit","input":null}]}}` + "\n"
	_ = os.WriteFile(p, []byte(body), 0o644)
	if _, ok := ptQTry(func() pyObj { s, _ := ptQTestEnv().extractSessionState(p); return s }); ok {
		t.Error("Edit with null input should hand off")
	}
	// A bare built-in slash command needs the installed-skill lookup.
	body = `{"type":"user","message":{"content":"<command-name>/status</command-name>"}}` + "\n"
	_ = os.WriteFile(p, []byte(body), 0o644)
	if _, ok := ptQTry(func() pyObj { s, _ := ptQTestEnv().extractSessionState(p); return s }); ok {
		t.Error("bare /status should hand off")
	}
	// An empty transcript is None.
	_ = os.WriteFile(p, nil, 0o644)
	if s, ok := ptQTry(func() bool { _, k := ptQTestEnv().extractSessionState(p); return k }); !ok || s {
		t.Error("empty transcript should be None")
	}
}

func TestPtQualityFirstTaskUserMessage(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "t.jsonl")
	body := `{"type":"user","isSidechain":true,"message":{"content":"side"}}` + "\r\n" +
		`{"type":"user","isMeta":true,"message":{"content":"meta"}}` + "\n" +
		`{"type":"user","message":{"id":"m7","content":"  first real task "}}` + "\n"
	_ = os.WriteFile(p, []byte(body), 0o644)
	text, id, found := ptQFirstTaskUserMessage(p)
	if !found || text != "first real task" || id != "m7" {
		t.Errorf("first: %q %v %v", text, id, found)
	}
}
