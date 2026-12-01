package main

import (
	"strings"
	"testing"
)

func TestPtQualityFormatContextFill(t *testing.T) {
	obj := func(js string) pyObj { return ptQRecOf(t, js) }
	cases := []struct {
		fill   any
		cached string
		want   string
	}{
		{float64(38), `{"model_context_window":1000000}`, "38% (1M window)"},
		{float64(38.4), `{"model_context_window":1000000,"model_context_window_source":"default 1M. more (x)"}`, "38% (1M window, source: default 1M)"},
		{float64(2.5), `{}`, "2%"},
		{"x", `{}`, "?%"},
		{nil, `{"model_context_window":200000}`, "?%"},
		{float64(76), `{"model_context_window":1000000,"compact_window":500000,"compact_window_reduced":true,"model_fill_pct":38.0,` +
			`"compact_window_source":"autoCompactWindow=500000"}`,
			"38% of 1M window (auto-compact at 500k, 76% of the way there, source: autoCompactWindow=500000)"},
		{float64(76), `{"model_context_window":1000000,"compact_window":500000,"compact_window_reduced":true}`,
			"38% of 1M window (auto-compact at 500k, 76% of the way there)"},
		{float64(50), `{"model_context_window":"1e6x"}`, "50%"},
		{float64(50), `{"model_context_window":600000,"compact_window":300000,"compact_window_reduced":true}`,
			"25% of 600k window (auto-compact at 300k, 50% of the way there)"},
	}
	for _, c := range cases {
		got, ok := ptQTry(func() string { return ptQFormatContextFill(c.fill, obj(c.cached)) })
		if !ok || got != c.want {
			t.Errorf("fill=%v %s: got %q ok=%v, want %q", c.fill, c.cached, got, ok, c.want)
		}
	}
	// A reduced window note via the window note only (fill is not a number there).
	if got := ptQFormatWindowNote(obj(`{"model_context_window":1000000,"compact_window":500000,"compact_window_reduced":true,"fill_pct":60}`)); got !=
		" (of 500k compact window, 30% of 1M model window)" {
		t.Errorf("reduced note: %q", got)
	}
}

func TestPtQualityStripANSI(t *testing.T) {
	in := "a\x1b[31mred\x1b[0m b\x1b]0;title\x07c\x07d\x1b]8;;http://x\x1b\\e"
	if got := ptQStripANSI(in); got != "ared bcde" {
		t.Errorf("strip: %q", got)
	}
	if got := ptQStripANSI("plain"); got != "plain" {
		t.Errorf("plain: %q", got)
	}
}

func TestPtQualityRenderSections(t *testing.T) {
	state := ptQRecOf(t, `{
	  "active_files":[["C:/a.go","modified","line 1-5"],["C:/b.go","modified",""]],
	  "recent_reads":["C:/r1","C:/r2"],
	  "decisions":["use Go"],
	  "open_questions":["why?"],
	  "agent_state":[["Explore","look"]],
	  "error_context":[["boom","fixed"]],
	  "todos":[["port it","in_progress"]],
	  "active_plan":"C:/docs/plans/p.md",
	  "current_step":{"last_user":"do the thing","last_assistant":"on it"},
	  "task_state":{"objective":{"text":"port the tick"},
	    "current_direction":[{"text":"keep going"}],
	    "user_constraints":[{"text":"never push"}],
	    "next_action":{"text":"wire it","basis":"requirements","source":{"kind":"todo_snapshot","id":null}},
	    "requirements":[{"text":"port it","status":"in_progress"},{"text":"ship","status":"weird"}],
	    "verified_facts":[{"text":"Bash: go test — passed"}],
	    "checks":[{"tool":"Bash","target":"go test","outcome":"completed"}],
	    "dead_ends":[],"assumptions":[{"text":"I think so."}]}}`)
	quality := ptQRecOf(t, `{"grade":"B","score":82.5,"model":"opus","topic":"ports",
	  "signals":{"a":90.0,"b":12,"c":55.5,"d":100},
	  "breakdown":{"context_fill_degradation":{"fill_pct":40.0,"model_context_window":1000000,"quality_curve":"flat","detail":"ok"}}}`)
	entries := []pyObj{ptQRecOf(t, `{"tool_name":"Bash","chars":9000,"tool_use_id":"tu9"}`)}
	got, ok := ptQTry(func() string {
		return ptQRenderCheckpointSections(ptQCheckpointSections(state, quality, entries), 12000)
	})
	if !ok {
		t.Fatal("handed off")
	}
	want := strings.Join([]string{
		"## Current direction\n- keep going",
		"## Session began\nSession began with: port the tick",
		"## User Constraints\n- never push",
		"## Next Action\n- wire it\n  (basis: requirements; source: todo_snapshot)",
		"## Requirements\n- [~] port it\n- [?] ship (weird)",
		"## Verified Facts\n- Bash: go test — passed",
		"## Checks Run\n- Bash go test: completed",
		"## Assumptions\n- I think so.",
		"## Modified Files\n- C:/a.go (line 1-5) [modified]\n- C:/b.go [modified]",
		"## Key Decisions\n- use Go",
		"## Context Quality\n- Score: B (82.5/100) | Fill: 40% (1M window) | Model: opus\n- Long-context curve: flat (ok)\n- Weakest signals: b=12, c=55.5, a=90.0\n- Topic hint: ports",
		"## Active Plan\n- C:/docs/plans/p.md",
		"## Recently Read\n- C:/r1\n- C:/r2",
		"## Open Questions\n- why?",
		"## Error Context\n- Error: boom\n  Fix: fixed",
		"## Agent State\n- Explore: look",
		"## Archived Tool Results\nThe following large tool results were archived and can be expanded:\n- Bash (9000 chars): expand tu9",
		"## Continuation\non it",
	}, "\n\n")
	if got != want {
		t.Errorf("render\n got %q\nwant %q", got, want)
	}
}

func TestPtQualityRenderShrink(t *testing.T) {
	long := func(n int) []string {
		l := []string{"## Big"}
		for i := 0; i < n; i++ {
			l = append(l, "- "+strings.Repeat("x", 98))
		}
		return l
	}
	secs := []ptQSection{
		{title: "Hard", lines: []string{"## Hard", "- must stay"}, tier: "hard"},
		{title: "Keep", lines: long(8), tier: "keep"},
		{title: "Opt", lines: long(8), tier: "optional", cut: 60},
	}
	got := ptQRenderCheckpointSections(secs, 900)
	if !strings.Contains(got, "- must stay") {
		t.Error("hard tier dropped")
	}
	// The optional section shrinks first: 8 lines -> halves (4 removed, 2, 1...) until the render fits.
	if !strings.Contains(got, "lines omitted; full state in the .json sidecar)") {
		t.Errorf("nothing omitted: %q", got)
	}
	if n := pyStrLen(got); n > 900 {
		t.Errorf("render is %d chars, budget 900", n)
	}
	// Per-section cap keeps the heading and what fits.
	kept, omitted := ptQCapSectionLines([]string{"## T", "aaaa", strings.Repeat("b", 50), "cc"}, 20)
	if strings.Join(kept, "|") != "## T|aaaa|cc" || omitted != 1 {
		t.Errorf("cap: %q %d", kept, omitted)
	}
}
