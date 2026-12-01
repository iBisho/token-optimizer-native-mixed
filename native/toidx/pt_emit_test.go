package main

import (
	"bytes"
	"testing"
)

func TestPtEmitMerge(t *testing.T) {
	cases := []struct {
		name         string
		parts        []string
		stdout, errs string
	}{
		{"none", []string{"", "  \n"}, "", ""},
		{"single json verbatim", []string{`{"systemMessage": "hi"}` + "\n"}, `{"systemMessage": "hi"}` + "\n", ""},
		{"plain only", []string{"line one\n", "line two\n"}, "line one\nline two\n", ""},
		{"merge two", []string{
			`{"hookSpecificOutput": {"hookEventName": "PostToolUse", "updatedToolOutput": "x"}}`,
			`{"systemMessage": "m"}` + "\n"},
			`{"systemMessage": "m", "hookSpecificOutput": {"hookEventName": "PostToolUse", "updatedToolOutput": "x"}}`, ""},
		{"later key wins, hook objects combine", []string{
			`{"a": 1, "hookSpecificOutput": {"k": 1, "j": 2}}`,
			`{"a": 2, "hookSpecificOutput": {"k": 3}, "b": "é"}`},
			"{\"a\": 2, \"b\": \"\\u00e9\", \"hookSpecificOutput\": {\"k\": 3, \"j\": 2}}", ""},
		{"plain next to json goes to stderr", []string{`{"a": 1}`, "note\n"}, `{"a": 1}`, "note\n"},
		{"a list is plain", []string{`[1, 2]`, `{"a": 1}`}, `{"a": 1}`, "[1, 2]"},
	}
	for _, c := range cases {
		var out, errb bytes.Buffer
		ptEmit(&out, &errb, c.parts)
		if out.String() != c.stdout || errb.String() != c.errs {
			t.Errorf("%s: stdout %q stderr %q, want %q / %q", c.name, out.String(), errb.String(), c.stdout, c.errs)
		}
	}
}
