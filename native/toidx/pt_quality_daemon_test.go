//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPtQualityDaemonPulsePlan(t *testing.T) {
	root := t.TempDir()
	ptQWrite(t, filepath.Join(root, "skills", "token-optimizer", "scripts", "measure.py"), "#")
	// The snapshot override sandboxes the pulse (the equivalence harness case).
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_SNAPSHOT_DIR": t.TempDir()})
	if p, ok := ptQTry(func() *ptQPulse { return e.planDaemonPulse("C:/py/python.exe", root) }); !ok || p != nil {
		t.Errorf("sandboxed: %v %v", p, ok)
	}
	if ptQDetachedPython(`C:\Users\x\AppData\Local\Microsoft\WindowsApps\python.exe`) != `C:\Users\x\AppData\Local\Microsoft\WindowsApps\python.exe` {
		t.Error("an MS Store alias keeps sys.executable")
	}
	dir := t.TempDir()
	ptQWrite(t, filepath.Join(dir, "pythonw.exe"), "")
	if got := ptQDetachedPython(filepath.Join(dir, "python.exe")); got != filepath.Join(dir, "pythonw.exe") {
		t.Errorf("pythonw twin: %s", got)
	}
}

func TestPtQualityWriteConfigFlag(t *testing.T) {
	snap := t.TempDir()
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_SNAPSHOT_DIR": snap})
	cfg := filepath.Join(snap, "config", "config.json")
	ptQWrite(t, cfg, `{"daemon_disabled": false, "v5_x": {"a": [1, 2]}}`)
	e.writeConfigFlag("last_daemon_midsession_probe", 1800000000, nil)
	data, _ := os.ReadFile(cfg)
	want := "{\r\n  \"daemon_disabled\": false,\r\n  \"v5_x\": {\r\n    \"a\": [\r\n      1,\r\n      2\r\n    ]\r\n  },\r\n" +
		"  \"last_daemon_midsession_probe\": 1800000000\r\n}\r\n"
	if string(data) != want {
		t.Errorf("config.json:\n%q\nwant\n%q", data, want)
	}
	if _, err := os.Stat(filepath.Join(snap, "config", ".config.lease")); err != nil {
		t.Error("config lease tombstone missing")
	}
	if !strings.Contains(string(data), "last_daemon_midsession_probe") {
		t.Error("flag not written")
	}
}
