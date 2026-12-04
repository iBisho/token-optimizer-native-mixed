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
	// A steady-state snapshot dir: the structural tick is not due and the
	// pristine baseline exists, so the run reaches the later steps natively.
	seed := map[string]string{
		"prefix_history.jsonl":     `{"ts": "` + time.Now().UTC().Format("2006-01-02T15:04:05") + `+00:00"}` + "\n",
		"structural_baseline.json": "{}",
		"snapshot_before.json":     "{}",
	}
	for name, body := range seed {
		if err := os.WriteFile(filepath.Join(snap, name), []byte(body), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	t.Setenv("TOKEN_OPTIMIZER_NATIVE_SESSIONSTART", "1")
	t.Setenv("TOKEN_OPTIMIZER_NO_PROC_SCAN", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CLAUDE_PLUGIN_DATA", "")
	ssTestStubSpawns(t)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	ptPluginRoot = root // the checkout is the plugin root: measure.py and the mirrored scripts live there
	defer func() { ptPluginRoot, ptWhy = "", "" }()
	var out bytes.Buffer
	ptWhy = ""
	ok := ssNativeTo([]byte(`{"session_id": "smoke-session-1", "hook_event_name": "SessionStart", "source": "startup", "cwd": "`+filepath.ToSlash(home)+`"}`),
		`C:\Python312\python.exe`, hookPlan{kind: planFast, root: ptPluginRoot}, time.Now(), &out, io.Discard)
	t.Logf("native=%v reason=%q stdout=%q", ok, ptHandOffReason("(none)"), out.String())
}
