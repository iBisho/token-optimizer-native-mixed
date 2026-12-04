package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A project folder with a non-ASCII name: the hint's descriptor (PureWindowsPath
// parts) and the served-path normalisation (os.path.realpath) must not hand off.
func TestUPSHintNonASCIIProject(t *testing.T) {
	b := newUPSBox(t)
	cwd := filepath.Join(b.home, "work", "Ünal")
	if err := os.MkdirAll(filepath.Join(cwd, "src"), 0o777); err != nil {
		t.Fatal(err)
	}
	b.checkpoint(t, "11111111-2222-3333-4444-555555555555-20261201-120000-u0123456789abcdef-stop.md",
		"# Checkpoint\nkeepwarm scheduler native binary port\n",
		`{"active_task": "Port the keepwarm scheduler", "session_id": "11111111-2222-3333-4444-555555555555",`+
			` "modified_files": [{"path": `+pyDumps(filepath.Join(cwd, "src", "sched.py"), true, false)+`}],`+
			` "recent_reads": [`+pyDumps(filepath.Join(cwd, "notes.txt"), true, false)+`]}`,
		10*time.Minute)
	e, _ := ptQualityEnvLive(time.Now())
	job := e.upsPlanContinuity(map[string]any{"prompt": "keepwarm scheduler native binary port",
		"session_id": "99999999-aaaa-bbbb-cccc-dddddddddddd", "cwd": cwd})
	if job == nil || !strings.Contains(job.hint, "Prior session hint:") {
		t.Fatalf("no hint: %+v", job)
	}
	if !strings.Contains(job.hint, "Ünal") {
		t.Errorf("the project name is missing from the hint:\n%s", job.hint)
	}
}
