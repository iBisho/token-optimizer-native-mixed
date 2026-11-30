package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Harmless-prefix chains whose effective command a pattern compressor takes
// (post_run_classify.eligible_effective) are native; shadow mode hands off.
func TestPtEligibleEffectivePlan(t *testing.T) {
	ptSandbox(t)
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot = "" }()
	var grep, diff strings.Builder
	for i := 0; i < 120; i++ {
		fmt.Fprintf(&grep, "src/pkg_%d/mod.py:%d:    value = compute(arg_%d)\n", i/4, (i%4)*7+1, i%4)
	}
	for f := 0; f < 12; f++ {
		fmt.Fprintf(&diff, "diff --git a/src/mod_%d.py b/src/mod_%d.py\n--- a/src/mod_%d.py\n+++ b/src/mod_%d.py\n@@ -1,18 +1,18 @@\n", f, f, f, f)
		for k := 0; k < 6; k++ {
			fmt.Fprintf(&diff, " context line %d\n-old value %d\n+new value %d\n", k, k, k)
		}
	}
	cases := []struct {
		command, stdout, stderr, mode string
		native                        bool
	}{
		{"cd /repo && rg -n compute src", grep.String(), "", "", true},
		{"cd /repo && git diff", diff.String(), "", "", true},
		{"cd /repo && LC_ALL=C git diff", diff.String(), "", "", true},
		{"cd /repo && git -C sub diff", diff.String(), "", "", true},
		{"cd /repo && LC_ALL=C git status", "On branch main\nChanges not staged for commit:\n" +
			strings.Repeat("\tmodified:   src/unstaged.py\n", 25), "", "", true},
		{"cd /repo && git -C sub diff --stat", strings.Repeat(" src/pkg/module.py |  4 +++-\n", 30) +
			" 30 files changed, 90 insertions(+), 30 deletions(-)\n", "", "", true},
		{"cd /repo && rg -n compute src", "", "rg: src: No such file", "", true},
		{"cd /repo && rg -n compute src", grep.String(), "", "shadow", false},
		{"cd /repo && rg -n compute src", grep.String(), "", "off", true},
	}
	for _, c := range cases {
		t.Setenv("TOKEN_OPTIMIZER_POST_RUN_CLASSIFY", c.mode)
		payload, _ := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Bash", "session_id": "s1",
			"tool_use_id": "toolu_e", "tool_input": map[string]any{"command": c.command},
			"tool_response": map[string]any{"stdout": c.stdout, "stderr": c.stderr, "interrupted": false, "isImage": false}})
		in, ok := ptParsePayload(payload)
		if !ok {
			t.Fatalf("parse %s", c.command)
		}
		if got := ptPlanPostTool(in, time.Now()) != nil; got != c.native {
			t.Errorf("%q mode=%q: native = %v, want %v", c.command, c.mode, got, c.native)
		}
	}
}
