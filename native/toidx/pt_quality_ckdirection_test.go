package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ptQRecOf(t *testing.T, js string) pyObj {
	t.Helper()
	v, err := pyJSONLoads(js)
	if err != nil {
		t.Fatal(err)
	}
	return v.(pyObj)
}

func TestPtQualityCommandTaskText(t *testing.T) {
	cases := []struct{ in, want string }{
		{"<command-name>/foo</command-name><command-args>bar baz</command-args>", "/foo bar baz"},
		{"<command-message>x</command-message>\n<command-name>foo</command-name>", "/foo"},
		{"<command-name>/compact</command-name>", ""},
		{"<command-name>/Clear</command-name>", ""},
		{"<command-name>/foo</command-name><command-name>/bar</command-name>", ""},
		{"<command-name>/foo</command-name> trailing", ""},
		{"<command-name>/foo</command-name>   \n", "/foo"},
		{"<command-name>/foo", ""},
		{"<command-args>only args</command-args>", ""},
	}
	for _, c := range cases {
		got, ok := ptQTry(func() string { return ptQCommandTaskText(c.in) })
		if !ok || got != c.want {
			t.Errorf("%q: got %q ok=%v, want %q", c.in, got, ok, c.want)
		}
	}
	// A bare built-in command needs the installed-skill lookup: hand-off.
	if _, ok := ptQTry(func() string { return ptQCommandTaskText("<command-name>/status</command-name>") }); ok {
		t.Error("bare /status should hand off")
	}
	// With arguments it is a task.
	if got, ok := ptQTry(func() string {
		return ptQCommandTaskText("<command-name>/status</command-name><command-args> now </command-args>")
	}); !ok || got != "/status now" {
		t.Errorf("status with args: %q %v", got, ok)
	}
}

func TestPtQualityTaskUserText(t *testing.T) {
	cases := []struct{ js, want string }{
		{`{"message":{"content":"  hello there  "}}`, "hello there"},
		{`{"isMeta":true,"message":{"content":"hello"}}`, ""},
		{`{"isCompactSummary":1,"message":{"content":"hello"}}`, ""},
		{`{"message":{"content":"<system-reminder>x</system-reminder>\n  real task"}}`, "real task"},
		{`{"message":{"content":"<system-reminder>unclosed"}}`, ""},
		{`{"message":{"content":"<local-command-stdout>noise</local-command-stdout>"}}`, ""},
		{`{"message":{"content":[{"type":"text","text":"one"},{"type":"tool_result","text":"no"},"two",{"type":"text","text":5}]}}`, "one\ntwo"},
		{`{"message":"plain"}`, "plain"},
		{`{"message":7}`, ""},
		{`{"message":{"content":"<command-name>/foo</command-name><command-args>x</command-args>"}}`, "/foo x"},
		{`{"message":{"content":"<command-name>/compact</command-name>"}}`, ""},
	}
	for _, c := range cases {
		rec := ptQRecOf(t, c.js)
		got, ok := ptQTry(func() string { return ptQTaskUserText(rec) })
		if !ok || got != c.want {
			t.Errorf("%s: got %q ok=%v, want %q", c.js, got, ok, c.want)
		}
	}
}

func TestPtQualityDirectionScan(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "t.jsonl")
	lines := []string{
		`{"type":"user","uuid":"u1","message":{"content":"Never push to main. Please look at the docs"}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}]}}`,
		`{"type":"user","uuid":"u2","message":{"content":"ok"}}`,
		`{"type":"user","uuid":"u3","isSidechain":true,"message":{"content":"always skip this one"}}`,
		`{"type":"user","uuid":"u4","message":{"content":"Please build the parser. You must keep the tests green?"}}`,
		`not json "user"`,
		`{"type":"user","uuid":"u5","message":{"content":"status"}}`,
		`{"type":"user","uuid":"u6","message":{"content":"Do the next step now"}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	type res struct{ d, c []any }
	got, ok := ptQTry(func() res { d, c := ptQDirectionScan(p); return res{d, c} })
	if !ok {
		t.Fatal("handed off")
	}
	gd, gc := pyDumps(got.d, true, false), pyDumps(got.c, true, false)
	wantD := `[{"text": "Never push to main. Please look at the docs", "source": {"kind": "user_message", "id": "u1"}}, ` +
		`{"text": "Please build the parser. You must keep the tests green?", "source": {"kind": "user_message", "id": "u4"}}, ` +
		`{"text": "Do the next step now", "source": {"kind": "user_message", "id": "u6"}}]`
	if gd != wantD {
		t.Errorf("direction\n got %s\nwant %s", gd, wantD)
	}
	// "must ... green?" ends with "?" so it is not a constraint.
	wantC := `[{"text": "Never push to main.", "source": {"kind": "user_message", "id": "u1"}}]`
	if gc != wantC {
		t.Errorf("constraints\n got %s\nwant %s", gc, wantC)
	}
}

func TestPtQualityMergeConstraints(t *testing.T) {
	mk := func(s string) any { return pyObj{{"text", s}} }
	cached := []any{mk("Never push"), mk("Always test"), 5, pyObj{{"x", 1}}}
	recent := []any{mk("never   PUSH"), mk("Only ASCII")}
	got := ptQMergeConstraints(recent, cached)
	if s := pyDumps(got, true, false); s != `[{"text": "Always test"}, {"text": "never   PUSH"}, {"text": "Only ASCII"}]` {
		t.Errorf("merge: %s", s)
	}
	many := make([]any, 12)
	for i := range many {
		many[i] = mk(strings.Repeat("x", i+1))
	}
	if n := len(ptQMergeConstraints(many, nil)); n != 8 {
		t.Errorf("cap: %d", n)
	}
}

func TestPtQualityReverseLinesWindow(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "big.jsonl")
	var b strings.Builder
	b.WriteString("first-line\n")
	b.WriteString(strings.Repeat("x", ptQDirWindowBytes))
	b.WriteString("\nlast-1\nlast-2")
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	var got []string
	ptQReverseLines(p, func(l []byte) bool { got = append(got, string(l)); return true })
	if len(got) != 2 || got[0] != "last-2" || got[1] != "last-1" {
		t.Errorf("window lines: %q", got)
	}
	small := filepath.Join(dir, "small.jsonl")
	_ = os.WriteFile(small, []byte("a\n\nb\nc"), 0o644)
	got = nil
	ptQReverseLines(small, func(l []byte) bool { got = append(got, string(l)); return true })
	if strings.Join(got, ",") != "c,b,a" {
		t.Errorf("small: %q", got)
	}
}

func TestPtQualityPreviousTaskState(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string, age time.Duration) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		_ = os.Chtimes(path, at, at)
	}
	write("sess01-20260101-000000-uaa.json", `{"session_id":"sess01","task_state":{"v":"old"}}`, 2*time.Hour)
	write("SESS01-20260101-000001-ubb.json", `{"session_id":"sess01","task_state":{"v":"new"}}`, time.Hour)
	write("sess01-20260101-000002-ucc.json", `{"session_id":"other","task_state":{"v":"foreign"}}`, 0)
	got := ptQPreviousTaskState(dir, "sess01")
	if s := pyDumps(got, true, false); s != `{"v": "new"}` {
		t.Errorf("previous: %s", s)
	}
	if got := ptQPreviousTaskState(dir, "unknown"); len(got) != 0 {
		t.Error("unknown session")
	}
	write("sess02-a.json", `[1]`, 0)
	if got := ptQPreviousTaskState(dir, "sess02"); len(got) != 0 {
		t.Error("non-dict JSON")
	}
}
