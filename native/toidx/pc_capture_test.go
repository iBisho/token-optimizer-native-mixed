package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func pcCapturePayload(tp, sid string) []byte {
	return []byte(`{"hook_event_name": "PreCompact", "trigger": "auto", "session_id": "` + sid +
		`", "transcript_path": ` + pyDumps(tp, true, false) + `}`)
}

func pcCheckpoints(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestPcCaptureWritesCheckpoint(t *testing.T) {
	for kind, suffix := range map[string]string{"capture": ".md", "failure": "-stop-failure.md"} {
		b := newUPSBox(t)
		tp, _ := b.shortSession(t, pcPostSID, time.Hour, time.Hour)
		var out, errb bytes.Buffer
		ptWhy = ""
		if !pcNativeTo(kind, pcCapturePayload(tp, pcPostSID), "", hookPlan{}, time.Now(), &out, &errb) {
			t.Fatalf("%s handed off: %s", kind, ptHandOffReason("?"))
		}
		if out.Len() != 0 {
			t.Errorf("%s printed %q: --quiet hooks print nothing", kind, out.String())
		}
		var md, js []string
		for _, f := range pcCheckpoints(t, b.ckDir) {
			switch {
			case strings.HasSuffix(f, suffix) && strings.HasPrefix(filepath.Base(f), pcPostSID+"-"):
				md = append(md, f)
			case strings.HasSuffix(f, ".json"):
				js = append(js, f)
			}
		}
		if len(md) != 1 || len(js) != 1 {
			t.Fatalf("%s: checkpoint files md=%v json=%v in %v", kind, md, js, pcCheckpoints(t, b.ckDir))
		}
		body, err := os.ReadFile(md[0])
		if err != nil {
			t.Fatal(err)
		}
		wantTrigger := "| Trigger: auto"
		if kind == "failure" {
			wantTrigger = "| Trigger: stop-failure"
		}
		text := strings.ReplaceAll(string(body), "\r\n", "\n") // text-mode write on Windows
		if !strings.HasPrefix(text, "# Session State Checkpoint\nGenerated: ") || !strings.Contains(text, wantTrigger) {
			t.Errorf("%s checkpoint header: %.200s", kind, body)
		}
	}
}

// A cold quality cache (no per-session cache file) is scored from the transcript.
func TestPcCaptureColdCache(t *testing.T) {
	b := newUPSBox(t)
	tp, cache := b.shortSession(t, pcPostSID, time.Hour, time.Hour)
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	ptWhy = ""
	if !pcNativeTo("capture", pcCapturePayload(tp, pcPostSID), "", hookPlan{}, time.Now(), &out, &errb) {
		t.Fatalf("handed off: %s", ptHandOffReason("?"))
	}
	if n := len(pcCheckpoints(t, b.ckDir)); n < 2 {
		t.Errorf("no checkpoint written for a cold cache: %v", pcCheckpoints(t, b.ckDir))
	}
}

// A transcript outside ~/.claude/projects is a forged hook input: nothing is
// written (compact_capture returns None) and nothing is printed.
func TestPcCaptureOutsideProjects(t *testing.T) {
	b := newUPSBox(t)
	outside := filepath.Join(b.home, "elsewhere.jsonl")
	if err := os.WriteFile(outside, []byte(`{"type": "user"}`+"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	ptWhy = ""
	if !pcNativeTo("capture", pcCapturePayload(outside, pcPostSID), "", hookPlan{}, time.Now(), &out, &errb) {
		t.Fatalf("handed off: %s", ptHandOffReason("?"))
	}
	if out.Len() != 0 || len(pcCheckpoints(t, b.ckDir)) != 0 {
		t.Errorf("a forged path wrote: out %q files %v", out.String(), pcCheckpoints(t, b.ckDir))
	}
}

func TestPcCaptureHandOffs(t *testing.T) {
	b := newUPSBox(t)
	tp, _ := b.shortSession(t, pcPostSID, time.Hour, time.Hour)
	var out, errb bytes.Buffer
	for name, payload := range map[string]string{
		"no transcript":      `{"session_id": "` + pcPostSID + `"}`,
		"empty transcript":   `{"session_id": "` + pcPostSID + `", "transcript_path": ""}`,
		"numeric transcript": `{"transcript_path": 5}`,
		"list session":       `{"session_id": ["a"], "transcript_path": ` + pyDumps(tp, true, false) + `}`,
		"missing file":       `{"session_id": "` + pcPostSID + `", "transcript_path": ` + pyDumps(tp+".gone", true, false) + `}`,
		"not an object":      `[1]`,
	} {
		ptWhy = ""
		if pcNativeTo("capture", []byte(payload), "", hookPlan{}, time.Now(), &out, &errb) {
			t.Errorf("%s answered natively", name)
		}
		if ptWhy == "" {
			t.Errorf("%s: no reason noted", name)
		}
	}
	if n := len(pcCheckpoints(t, b.ckDir)); n != 0 {
		t.Errorf("a hand-off wrote %d checkpoint files", n)
	}
}
