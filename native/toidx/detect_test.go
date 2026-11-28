package main

import (
	"strings"
	"testing"
)

// The detect projection keeps the fields the five transcript detectors read
// byte for byte (raw JSON, no re-escaping) and drops everything else.
func TestProjectDetect(t *testing.T) {
	deep := strings.Repeat("[", detectMaxDepth+1) + strings.Repeat("]", detectMaxDepth+1)
	cases := []struct{ in, want string }{
		{ // tool_use input copied raw (str(input)[:200] groups retries)
			`{"type":"assistant","uuid":"u","message":{"id":"m","usage":{"output_tokens":5,"thinking_tokens":30},` +
				`"content":[{"type":"text","text":"hi"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls  <a>&","b":[1, 2.50]}}]}}`,
			`{"type":"assistant","message":{"usage":{"output_tokens":5,"thinking_tokens":30},` +
				`"content":[{"type":"tool_use","name":"Bash","input":{"command":"ls  <a>&","b":[1, 2.50]}}]}}`,
		},
		{`{"type":"assistant","message":"oops"}`, `{"type":"assistant","message":"oops"}`},
		{`{"type":"assistant","message":{"content":"x","usage":{}}}`, `{"type":"assistant","message":{"usage":{}}}`},
		{ // user: text blocks only, tool_result blocks dropped
			`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"big"},` +
				`"s",{"type":"text","text":"please é fix","cache_control":{}}]}}`,
			`{"type":"user","message":{"content":[{"type":"text","text":"please é fix"}]}}`,
		},
		{`{"type":"user","message":{"content":"hello <b>&\n"}}`, `{"type":"user","message":{"content":"hello <b>&\n"}}`},
		{`{"type":"user","message":["a"]}`, `{"type":"user","message":["a"]}`},
		{`{"type":"user","message":{"content":null}}`, `{"type":"user","message":{"content":null}}`},
		{`{"type":"user"}`, `{"type":"user"}`},
		{ // duplicate keys: the last one wins, as in json.loads
			`{"type":"system","type":"user","message":{"content":"a"}}`, `{"type":"user","message":{"content":"a"}}`,
		},
		{`{"type":"tool_result","content":[{"x":1}],"is_error":true,"extra":1}`, `{"type":"tool_result","content":[{"x":1}],"is_error":true}`},
		// Not a dict (the detectors raise on it), JSON Python may read
		// differently, a bare "\r" and deep nesting: copied verbatim.
		{`[1,2]`, `[1,2]`},
		{`{"type":"assistant","n":NaN}`, `{"type":"assistant","n":NaN}`},
		{"{\"type\":\"user\",\"x\":\"\r\"}", "{\"type\":\"user\",\"x\":\"\r\"}"},
		{deep, deep},
		// CRLF line ending: parsed like any other line.
		{`{"type":"user","message":{"content":"a\rb"}}` + "\r", `{"type":"user","message":{"content":"a\rb"}}`},
	}
	for _, c := range cases {
		got, keep := projectDetect([]byte(c.in + "\n"))
		if !keep || string(got) != c.want {
			t.Errorf("projectDetect(%q) = %q, %v; want %q", c.in, got, keep, c.want)
		}
	}
	for _, in := range []string{`{"type":"progress","data":{"x":1}}`, `{"type":1}`, `{}`, `   `, ``} {
		if got, keep := projectDetect([]byte(in + "\n")); keep {
			t.Errorf("projectDetect(%q) kept %q; want dropped", in, got)
		}
	}
}
