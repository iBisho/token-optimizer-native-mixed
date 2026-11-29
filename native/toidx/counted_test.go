package main

import (
	"strings"
	"testing"

	"github.com/valyala/fastjson"
)

func runCounted(t *testing.T, lines []string, sidechain bool) (out string, fallback string) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			fe, ok := r.(fallbackErr)
			if !ok {
				panic(r)
			}
			fallback = fe.reason
		}
	}()
	var p fastjson.Parser
	return string(computeCounted(strings.NewReader(strings.Join(lines, "\n")), sidechain, &p)), ""
}

var countedLines = []string{
	// Two chunks of one request: the second fills the cache fields from the
	// first and keeps the first real model.
	`{"type":"assistant","timestamp":"2026-01-05T10:00:05.123Z","requestId":"r1","message":{"model":"claude-x",` +
		`"usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5,` +
		`"cache_creation":{"ephemeral_1h_input_tokens":3,"ephemeral_5m_input_tokens":2}},` +
		`"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls -la"}}]}}`,
	`{"type":"assistant","timestamp":"2026-01-05T10:00:06Z","requestId":"r1","message":{"model":"<synthetic>","usage":{"input_tokens":12,"output_tokens":9}}}`,
	// A marker (sized) and the archived tool result it belongs to.
	`{"type":"user","timestamp":"2026-01-05T10:00:07Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1",` +
		`"content":[{"type":"text","text":"x [Full result archived (12,345 chars) saved]"}]}]}}`,
	`{"type":"system","subtype":"compact_boundary","timestamp":"2026-01-05T09:59:00Z"}`,
	// A sidechain turn: skipped in a parent, but its timestamp still moves last_ts.
	`{"type":"assistant","isSidechain":true,"timestamp":"2026-01-05T10:01:00Z","message":{"usage":{"input_tokens":1}}}`,
	// A float usage value: no prompt tokens; the turn sorts first.
	`{"type":"assistant","timestamp":"2026-01-05T09:00:00Z","message":{"id":"m2","model":"m","usage":{"input_tokens":1.5}}}`,
	`{"type":"assistant" broken`,
	`{"type":"user","timestamp":"2026-01-05T10:02:00Z","message":{"content":"Full result archived"}}`,
}

func TestCountedWalkAndIndex(t *testing.T) {
	results := `"results":[["2026-01-05T10:00:07","toolu_1","Bash","ls -la",12345]]`
	markers := `"markers":[["2026-01-05T10:00:06",3086],["2026-01-05T09:00:00",null]]`
	want := `{"turns":[["2026-01-05T09:00:00","m",null,null],["2026-01-05T10:00:05","claude-x",117,[5,3,2,100]]],` +
		`"compacts":["2026-01-05T09:59:00"],` + markers + `,` + results + `}`
	if got, fb := runCounted(t, countedLines, false); got != want || fb != "" {
		t.Errorf("parent:\n got %s (fallback %q)\nwant %s", got, fb, want)
	}
	wantSide := `{"turns":[["2026-01-05T09:00:00","m",null,null],["2026-01-05T10:00:05","claude-x",117,[5,3,2,100]],` +
		`["2026-01-05T10:01:00",null,1,[0,0,0,0]]],"compacts":["2026-01-05T09:59:00"],` + markers + `,` + results + `}`
	if got, fb := runCounted(t, countedLines, true); got != wantSide || fb != "" {
		t.Errorf("sidechain:\n got %s (fallback %q)\nwant %s", got, fb, wantSide)
	}
}

func TestCountedMarkersPythonRaises(t *testing.T) {
	// int("") raises in Python when markers are collected: markers is null,
	// the rest stays usable.
	got, fb := runCounted(t, []string{`{"type":"user","message":{"content":"Full result archived (,,, chars)"}}`}, false)
	if fb != "" || got != `{"turns":[],"compacts":[],"markers":null,"results":[]}` {
		t.Errorf("got %s (fallback %q)", got, fb)
	}
}

func TestCountedFallbacks(t *testing.T) {
	cases := map[string]string{
		"one-digit month":    `{"type":"assistant","timestamp":"2026-1-05T10:00:00.000Z","message":{"usage":{"input_tokens":1}}}`,
		"NaN":                `{"type":"assistant","usage":NaN}`,
		"bool usage":         `{"type":"assistant","timestamp":"2026-01-05T10:00:00Z","message":{"usage":{"input_tokens":true}}}`,
		"non-string id":      `{"type":"assistant","message":{"content":[{"type":"tool_use","id":7}]}}`,
		"unicode digit":      `{"type":"user","timestamp":"2026-01-05T10:00:00Z","message":{"content":[{"type":"tool_result","content":"[Full result archived (` + "١٢" + ` chars"}]}}`,
		"lone surrogate":     `{"type":"assistant","x":"\ud800"}`,
		"Feb 30":             `{"type":"assistant","timestamp":"2026-02-30T10:00:00Z","message":{"usage":{"input_tokens":1}}}`,
		"invalid utf-8":      "{\"type\":\"assistant\",\"x\":\"\xff\"}",
		"leap second":        `{"type":"system","subtype":"compact_boundary","timestamp":"2026-01-05T23:59:60Z"}`,
		"non-string tool id": `{"type":"user","timestamp":"2026-01-05T10:00:00Z","message":{"content":[{"type":"tool_result","tool_use_id":1}]}}`,
	}
	for name, line := range cases {
		if got, fb := runCounted(t, []string{line}, false); fb == "" {
			t.Errorf("%s: no fallback, got %s", name, got)
		}
	}
	// Python surely fails on these too: skipped, no fallback.
	for _, line := range []string{
		`{"type":"assistant","timestamp":"T2026-01-05","message":{"usage":{"input_tokens":1}}}`,
		`{"type":"assistant","timestamp":12345,"message":{"usage":{"input_tokens":1}}}`,
		`{"type":"assistant" truncated`,
		`["assistant"]`,
	} {
		if got, fb := runCounted(t, []string{line}, false); fb != "" || got != `{"turns":[],"compacts":[],"markers":[],"results":[]}` {
			t.Errorf("%s: got %s (fallback %q)", line, got, fb)
		}
	}
}

func TestCountedTSAndLastRunes(t *testing.T) {
	var p fastjson.Parser
	v, _ := p.Parse(`"2024-02-29T23:59:59.5+02:00"`)
	if sec, iso, ok := countedTS(v); !ok || iso != "2024-02-29T23:59:59" || sec != 1709251199 {
		t.Errorf("got %d %q %v", sec, iso, ok)
	}
	if got := lastRunes("aé€😀b", 3); got != "€😀b" {
		t.Errorf("lastRunes = %q", got)
	}
}
