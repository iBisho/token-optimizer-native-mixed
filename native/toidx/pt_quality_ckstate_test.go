package main

import (
	"strings"
	"testing"
)

func TestPtQualityBuildTaskState(t *testing.T) {
	ts, ok := ptQTry(func() pyObj {
		return ptQBuildTaskState(
			[]ptQTextSrc{{"Port the hook to Go. It must stay byte-identical.", "u1"}, {"  ", "u2"}, {"Never push to main without asking!", "u3"}},
			[]ptQTextSrc{{"I think the parser is done. Running the tests now.", "a1"}},
			[]ptQToolCall{{"t1", "Bash", "go test ./..."}, {"t2", "Bash", "make lint"}, {"t3", "Read", "C:/x.go"}},
			[]ptQToolResultObs{{"t1", false, "ok  \tpkg\t0.5s\n12 passed"}, {"t2", true, "error: lint failed"}},
			[]ptQTodo{{"write tests", "completed"}, {"wire the hook", "in_progress"}},
			[]ptQChanged{{"C:/x.go", "modified"}}, nil)
	})
	if !ok {
		t.Fatal("handed off")
	}
	got := pyDumps(ts, true, false)
	for _, want := range []string{
		`"objective": {"text": "Port the hook to Go. It must stay byte-identical.", "source": {"kind": "user_message", "id": "u1"}}`,
		`"user_constraints": [{"text": "It must stay byte-identical.", "source": {"kind": "user_message", "id": "u1"}}, {"text": "Never push to main without asking!", "source": {"kind": "user_message", "id": "u3"}}]`,
		`"verified_facts": [{"text": "Bash: go test ./... \u2014 passed", "source": {"kind": "tool_result", "id": "t1"}}]`,
		`"assumptions": [{"text": "I think the parser is done.", "source": {"kind": "assistant_message", "id": "a1"}}]`,
		`"dead_ends": [{"text": "failed: Bash make lint", "tool": "Bash", "target": "make lint", "source": {"kind": "tool_result", "id": "t2"}}]`,
		`"next_action": {"text": "wire the hook", "basis": "requirements", "source": {"kind": "todo_snapshot", "id": null}}`,
		`"done_condition": null`,
		`"unknown_fields": ["done_condition"]`,
		`{"tool": "Read", "target": "C:/x.go", "outcome": "unknown", "explicit_success": false, "source_id": "t3", "source": {"kind": "tool_result", "id": "t3"}}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s\nin %s", want, got)
		}
	}
	if ptQResultExcerpt(strings.Repeat("a", 2001)) != strings.Repeat("a", 500)+"\n…\n"+strings.Repeat("a", 1500) {
		t.Error("result_excerpt")
	}
}
