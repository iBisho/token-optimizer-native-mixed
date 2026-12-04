package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSsEnvelope(t *testing.T) {
	cases := []struct {
		name  string
		parts []string
		want  string
	}{
		{"nothing", nil, ""},
		{"blank parts", []string{"  \n", ""}, ""},
		{"one system message", []string{`{"systemMessage": "hi"}` + "\n"},
			`{"systemMessage": "hi"}` + "\n"},
		{"plain text becomes context", []string{"restored state\n"},
			`{"hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": "restored state"}, "continue": true}` + "\n"},
		{"messages join, text and json keep order",
			[]string{`{"systemMessage": "a"}` + "\n", "plain one\n", `{"systemMessage": "b"}` + "\n"},
			`{"systemMessage": "a\n\nb", "hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": "plain one"}, "continue": true}` + "\n"},
		{"carried flags first",
			[]string{`{"continue": false, "stopReason": "x", "systemMessage": "m"}` + "\n" + "tail\n"},
			`{"continue": false, "stopReason": "x", "systemMessage": "m", "hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": "tail"}}` + "\n"},
		{"a single object is sanitized",
			[]string{`{"decision": "block", "systemMessage": "m", "hookSpecificOutput": {"additionalContext": "  "}}`},
			`{"systemMessage": "m", "hookSpecificOutput": {"hookEventName": "SessionStart"}}` + "\n"},
	}
	for _, c := range cases {
		if got := ssEnvelope(c.parts); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

func TestSsSourceWord(t *testing.T) {
	c := &ssCtx{in: map[string]any{}}
	check := func(in map[string]any, compact, reset bool) {
		t.Helper()
		c.in = in
		if got := c.isCompactStart(); got != compact {
			t.Errorf("%v: compact %v want %v", in, got, compact)
		}
		if got := c.isContextReset(); got != reset {
			t.Errorf("%v: reset %v want %v", in, got, reset)
		}
	}
	check(map[string]any{}, false, false)
	check(map[string]any{"source": "startup"}, false, false)
	check(map[string]any{"source": " Compact "}, true, true)
	check(map[string]any{"source": "CLEAR"}, false, true)
	check(map[string]any{"source": nil}, false, false)
	check(map[string]any{"source": "resume", "is_compact": true}, true, true)
	check(map[string]any{"is_compact": json.Number("0")}, false, false)
	check(map[string]any{"is_compact": json.Number("2")}, true, true)
	check(map[string]any{"is_compact": "yes"}, true, true)

	defer func() {
		r := recover()
		if _, is := r.(ptQUnsure); !is {
			t.Fatalf("a numeric source must be refused, got %v", r)
		}
	}()
	c.in = map[string]any{"source": 5}
	c.isCompactStart()
}

func TestSsBudget(t *testing.T) {
	c := &ssCtx{}
	if got := c.budget(8, 3); got != 8 {
		t.Errorf("no deadline: %v", got)
	}
	if c.pending != 2 {
		t.Errorf("pending %d", c.pending)
	}
	c.dl = startPtDeadline(18, os.Stderr)
	defer c.dl.cancel()
	// 2 pending after this call is 1 -> divisor 2 -> 9 s fair, capped by the default
	if got := c.budget(8, -1); got != 8 {
		t.Errorf("fair share capped by the default: %v", got)
	}
	if got := c.budget(100, -1); got < 17.9 || got > 18 {
		t.Errorf("the last subcommand gets all that remains: %v", got)
	}
}

func TestSsWriteDiagnostics(t *testing.T) {
	snap := t.TempDir()
	ssWriteDiagnostics(snap, "--- step ---\nline")
	data, err := os.ReadFile(filepath.Join(snap, ssDiagName))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "--- step ---\r\nline\r\n" {
		t.Errorf("log %q", got)
	}
	ssWriteDiagnostics(snap, strings.Repeat("x", ssDiagCap+10))
	st, _ := os.Stat(filepath.Join(snap, ssDiagName))
	if st.Size() != ssDiagCap {
		t.Errorf("log not capped: %d", st.Size())
	}
}
