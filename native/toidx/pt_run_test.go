package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The repo's Python must be the code pt_*.go mirrors. When this fails,
// re-check the changed module against its port (see native/README.md,
// "Hook front door"), then update postToolNativePins with
// `git rev-parse HEAD:<file>`.
func TestPostToolNativePins(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, pin := range postToolNativePins {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(pin.rel)))
		if err != nil {
			t.Fatal(err)
		}
		if got := gitBlobID(data); got != pin.blob {
			t.Errorf("%s changed: blob %s, pinned %s", pin.rel, got, pin.blob)
		}
	}
	if !pinsMatch(root, postToolNativePins) {
		t.Fatal("pinsMatch(repo root) = false")
	}
}

// ptSandbox points every location the port resolves at temp dirs.
func ptSandbox(t *testing.T) (snap, home string) {
	t.Helper()
	snap, home = t.TempDir(), t.TempDir()
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_SESSION_ID", "TOKEN_OPTIMIZER_REDACT_PATTERNS_FILE",
		"MAX_MCP_OUTPUT_TOKENS", "TOKEN_OPTIMIZER_HOLDOUT", "TOKEN_OPTIMIZER_NO_UPDATED_TOOL_OUTPUT",
		"CLAUDE_CODE_REMOTE", "CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE", "CLAUDE_CODE_REMOTE_SESSION_ID",
		"CLAUDE_CODE_CONTAINER_ID", "TOKEN_OPTIMIZER_REMOTE_HOST", "TOKEN_OPTIMIZER_CLOUD_KIT_VERSION",
		"TOKEN_OPTIMIZER_HOOK_BUDGET_MS", "CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA"} {
		t.Setenv(k, "")
	}
	// Unset, not empty: thrash_guard reads these with int(os.environ.get(...)),
	// and int("") fails its import (Go then rightly hands off).
	for _, k := range []string{"TOKEN_OPTIMIZER_FAIL_STREAK_THRESHOLD", "TOKEN_OPTIMIZER_INLINE_SCRIPT_THRESHOLD"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	return snap, home
}

func TestPtPlanDecisions(t *testing.T) {
	_, home := ptSandbox(t)
	file := filepath.Join(home, "f.py")
	write(t, file, "x = 1\n")
	fileJSON := strings.ReplaceAll(file, `\`, `\\`)
	big := strings.Repeat("y", 5000)
	cases := []struct {
		payload string
		native  bool
	}{
		{`{"tool_name":"Edit","session_id":"s1","tool_input":{"file_path":"` + fileJSON + `"},"tool_response":{"filePath":"x"}}`, true},
		{`{"tool_name":"Write","session_id":"s1","tool_input":{"file_path":"relative.py"}}`, false},
		{`{"tool_name":"Read","session_id":"s1","tool_use_id":"t1","tool_response":"short text"}`, true},
		{`{"tool_name":"Read","session_id":"s1","tool_use_id":"t1","tool_response":"` + big + `"}`, true},
		{`{"tool_name":"Grep","session_id":"s1","tool_use_id":"t1","tool_response":"` + big + `"}`, false},
		{`{"tool_name":"mcp__a__b","session_id":"s1","tool_use_id":"t1","tool_response":"` + big + `"}`, false},
		{`{"tool_name":"Grep","session_id":"s1","tool_response":{"mode":"files_with_matches","filenames":["a"]}}`, true},
		{`{"tool_name":"mcp__srv__tool","session_id":"s1","tool_response":[{"type":"text","text":"ok"}]}`, true},
		{`{"tool_name":"Bash","session_id":"s1","tool_input":{"command":"ls"},"tool_response":{"stdout":"a\nb","stderr":""}}`, true},
		{`{"tool_name":"Bash","session_id":"s1","tool_input":{"command":"ls"},"tool_response":{"stdout":"` + strings.Repeat("z", 200) + `","stderr":"","exit_code":true}}`, false},
		{`{"tool_name":"Bash","session_id":"s1","tool_input":{"command":"python C:/x/measure.py expand x"},"tool_response":{"stdout":"a"}}`, false},
		{`{"tool_name":"PowerShell","session_id":"s1","tool_input":{"command":"dir"},"tool_response":"ok"}`, true},
		{`{"tool_name":"WebFetch","session_id":"s1"}`, true},
		{`{"tool_name":5}`, false},
		{`{"tool_name":"Read","session_id":"bad id"}`, false},
		{`{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","session_id":"s1","error":"Exit code 1\nboom","tool_input":{"command":"make"}}`, true},
		{`{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","session_id":"s1","error":"Exit code ١","tool_input":{"command":"make"}}`, false},
	}
	for _, c := range cases {
		in, ok := ptParsePayload([]byte(c.payload))
		if !ok {
			t.Fatalf("parse %s", c.payload)
		}
		if got := ptPlanPostTool(in, time.Now()) != nil; got != c.native {
			t.Errorf("%.120s: native = %v, want %v", c.payload, got, c.native)
		}
	}
}

func TestPtExecuteEditAndBash(t *testing.T) {
	snap, home := ptSandbox(t)
	file := filepath.Join(home, "g.go")
	write(t, file, "package g\n")
	fileJSON := strings.ReplaceAll(file, `\`, `\\`)
	run := func(payload string) (string, string) {
		in, ok := ptParsePayload([]byte(payload))
		if !ok {
			t.Fatalf("parse %s", payload)
		}
		p := ptPlanPostTool(in, time.Now())
		if p == nil {
			t.Fatalf("not native: %s", payload)
		}
		var out, errb bytes.Buffer
		p.execute(&out, &errb)
		return out.String(), errb.String()
	}
	if out, errs := run(`{"tool_name":"Edit","session_id":"s9","tool_input":{"file_path":"` + fileJSON + `"}}`); out != "" || errs != "" {
		t.Fatalf("edit printed %q %q", out, errs)
	}
	s := newPtStore(snap, "s9")
	v, ok, err := s.getMeta("current_mode")
	if err != nil || !ok || v != "general" {
		t.Errorf("current_mode %v %v %v", v, ok, err)
	}
	real, _ := ptResolveExisting(file)
	if v, ok, _ := s.getMeta("checkpoint_edit:" + ptSHA256Hex(real)); !ok || v != "1" {
		t.Errorf("edit fingerprint missing")
	}
	s.close()
	bash := `{"tool_name":"Bash","session_id":"s9","tool_input":{"command":"git status"},"tool_response":{"stdout":"clean\n","stderr":""}}`
	var last string
	for i := 0; i < 3; i++ {
		last, _ = run(bash)
	}
	if !strings.HasPrefix(last, `{"hookSpecificOutput": {"hookEventName": "PostToolUse", "updatedToolOutput": {"stdout": "clean\n", "stderr": "", "interrupted": false, "isImage": false}, "additionalContext": "[Token Optimizer: `+"`git status`"+` has run 3 times`) || !strings.HasSuffix(last, "]\"}}\n") {
		t.Fatalf("third run: %q", last)
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	row, err := db.queryRow("SELECT COUNT(*), MIN(gate), MIN(reason), MIN(tokens) FROM bash_coverage")
	if err != nil || row[0] != int64(3) || row[1] != "error_or_short" || row[2] != "short" || row[3] != int64(2) {
		t.Fatalf("coverage rows %v %v", row, err)
	}
}
