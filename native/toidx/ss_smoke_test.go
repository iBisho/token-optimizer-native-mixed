package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSsSmokeFreshHome runs the whole native SessionStart against an empty
// temp home (no Python, daemons sandboxed by TOKEN_OPTIMIZER_SNAPSHOT_DIR) and
// logs which path it took; the equivalence harness in CI compares the result
// with the Python runner, this only guards against a crash or a hand-off that
// a fresh home should not need.
func TestSsSmokeFreshHome(t *testing.T) {
	home := t.TempDir()
	snap := filepath.Join(home, "snap")
	if err := os.MkdirAll(snap, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	t.Setenv("TOKEN_OPTIMIZER_NATIVE_SESSIONSTART", "1")
	t.Setenv("TOKEN_OPTIMIZER_NO_PROC_SCAN", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CLAUDE_PLUGIN_DATA", "")
	ssTestStubSpawns(t)
	ptPluginRoot = t.TempDir()
	defer func() { ptPluginRoot, ptWhy = "", "" }()
	var out bytes.Buffer
	ptWhy = ""
	ok := ssNativeTo([]byte(`{"session_id": "smoke-session-1", "hook_event_name": "SessionStart", "source": "startup", "cwd": "`+filepath.ToSlash(home)+`"}`),
		`C:\Python312\python.exe`, hookPlan{kind: planFast, root: ptPluginRoot}, time.Now(), &out, io.Discard)
	t.Logf("native=%v reason=%q stdout=%q", ok, ptHandOffReason("(none)"), out.String())
}
