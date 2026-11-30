package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPtHandOffReasons(t *testing.T) {
	ptSandbox(t)
	big := strings.Repeat("src/a.py:1:x = compute(y)\n", 40)
	cases := []struct {
		payload, env, want string
	}{
		{`{"tool_name":"Bash","session_id":"s1","tool_input":{"command":"ls"},"tool_response":{"stdout":"a"}}`, "TOKEN_OPTIMIZER_HOLDOUT", "bash_holdout"},
		{`{"tool_name":"Bash","session_id":"s1","tool_input":{"command":"rg \"a|b\" src"},"tool_response":{"stdout":"` + strings.ReplaceAll(big, "\n", `\n`) + `"}}`, "", "bash_pipe_in_token"},
		{`{"tool_name":"Bash","session_id":"s1","tool_input":{"command":"python measure.py expand x"},"tool_response":{"stdout":"a"}}`, "", "expand_recovery"},
		{`{"tool_name":"mcp__a__b","session_id":"s1","tool_response":"` + strings.Repeat("y", 5000) + `"}`, "MAX_MCP_OUTPUT_TOKENS", "mcp_cap"},
		{`{"tool_name":5}`, "", "payload"},
		{`not json`, "", "payload"},
	}
	for _, c := range cases {
		if c.env != "" {
			t.Setenv(c.env, "1")
		}
		var out, errb bytes.Buffer
		if ptNativeTo([]byte(c.payload), time.Now(), &out, &errb) {
			t.Errorf("%.60s: answered natively", c.payload)
		} else if got := ptHandOffReason("plan"); got != c.want {
			t.Errorf("%.60s: reason %q, want %q", c.payload, got, c.want)
		}
		if c.env != "" {
			os.Unsetenv(c.env)
		}
	}
	var out, errb bytes.Buffer
	if !ptNativeTo([]byte(`{"tool_name":"WebFetch","session_id":"s1"}`), time.Now(), &out, &errb) || ptWhy != "" {
		t.Errorf("a native call must leave no reason, got %q", ptWhy)
	}
}

func TestPtRecordHandOff(t *testing.T) {
	_, home := ptSandbox(t)
	dir := filepath.Join(home, ".cache", "token-optimizer", "native-hook")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "posttool-handoffs-2000-01-01.log")
	recent := filepath.Join(dir, "posttool-handoffs-2026-11-29.log")
	for _, p := range []string{old, recent} {
		if err := os.WriteFile(p, []byte("00:00:00 x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 1, 9, 30, 5, 0, time.Local)
	ptRecordHandOff("quality_due", now)
	ptRecordHandOff("pins\nx", now.Add(time.Second))
	data, err := os.ReadFile(filepath.Join(dir, "posttool-handoffs-2026-12-01.log"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "09:30:05 quality_due\n09:30:06 pins_x\n" {
		t.Errorf("log %q", got)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("a day file older than 30 days must be pruned")
	}
	if _, err := os.Stat(recent); err != nil {
		t.Error("a recent day file must stay")
	}
}
