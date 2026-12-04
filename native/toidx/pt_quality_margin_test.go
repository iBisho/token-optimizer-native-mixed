package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var ptQMarginLines = []string{
	`{"type":"user","timestamp":"2026-11-30T10:00:00.000Z","message":{"content":"run the build"}}`,
	`{"type":"assistant","timestamp":"2026-11-30T10:00:05.000Z","message":{"model":"claude-opus-5-5","content":[{"type":"text","text":"Running it now."}],` +
		`"usage":{"input_tokens":1200,"cache_read_input_tokens":8000,"cache_creation_input_tokens":0,"output_tokens":50}}}`,
}

// ptQMarginClock makes the late check see `shift` more than the wall clock.
func ptQMarginClock(t *testing.T, shift time.Duration) {
	t.Helper()
	old := ptQLateNow
	ptQLateNow = func() time.Time { return time.Now().Add(shift) }
	t.Cleanup(func() { ptQLateNow = old })
}

// A marker inside the band whose late check still finds it young: the gate's
// `return 0`, answered natively, nothing written.
func TestPtQualityMarginNotDue(t *testing.T) {
	home, transcript := ptQTickHome(t, ptQMarginLines, 117*time.Second)
	qdir := filepath.Join(home, ".claude", "token-optimizer")
	cache := filepath.Join(qdir, "quality-cache-eq-tick.json")
	marker := filepath.Join(qdir, ".quality-cache-throttle-eq-tick")
	before, _ := os.ReadFile(cache)
	mst, _ := os.Stat(marker)
	var out, errb bytes.Buffer
	if !ptNativeTo(ptQTickPayload(transcript), time.Now(), &out, &errb) {
		t.Fatalf("handed off: %q", ptWhy)
	}
	if out.Len() != 0 {
		t.Errorf("stdout %q", out.String())
	}
	after, _ := os.ReadFile(cache)
	if !bytes.Equal(before, after) {
		t.Errorf("a young marker rewrote the cache: %s", after)
	}
	if st, _ := os.Stat(marker); !st.ModTime().Equal(mst.ModTime()) {
		t.Error("the throttle marker was touched")
	}
	if _, err := os.Stat(filepath.Join(home, "snap", "cohort_tripwire.json")); err == nil {
		t.Error("the tripwire ran on a tick that was not due")
	}
}

// The marker turns 120 s old while the earlier handlers run: the late check
// finds it due and the tick runs as a tick that was due at the start.
func TestPtQualityMarginLateDue(t *testing.T) {
	home, transcript := ptQTickHome(t, ptQMarginLines, 117*time.Second)
	ptQMarginClock(t, 10*time.Second)
	qdir := filepath.Join(home, ".claude", "token-optimizer")
	var out, errb bytes.Buffer
	if !ptNativeTo(ptQTickPayload(transcript), time.Now(), &out, &errb) {
		t.Fatalf("handed off: %q", ptWhy)
	}
	data, err := os.ReadFile(filepath.Join(qdir, "quality-cache-eq-tick.json"))
	if err != nil || !strings.Contains(string(data), `"parse_reason": null`) || !strings.Contains(string(data), `"session_file": "eq-tick.jsonl"`) {
		t.Fatalf("cache not rewritten: %v %q", err, data)
	}
	if st, err := os.Stat(filepath.Join(qdir, ".quality-cache-throttle-eq-tick")); err != nil || time.Since(st.ModTime()) > 30*time.Second {
		t.Errorf("throttle marker not touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "snap", "cohort_tripwire.json")); err != nil {
		t.Errorf("cohort tripwire sidecar: %v", err)
	}
}

// A late tick whose plan is unsure cannot hand off (the earlier handlers wrote):
// it is dropped, the marker stays old and the next call plans it up front.
func TestPtQualityMarginLateUnsureIsDropped(t *testing.T) {
	home, _ := ptQTickHome(t, ptQMarginLines, 117*time.Second)
	ptQMarginClock(t, 10*time.Second)
	qdir := filepath.Join(home, ".claude", "token-optimizer")
	cache := filepath.Join(qdir, "quality-cache-eq-tick.json")
	marker := filepath.Join(qdir, ".quality-cache-throttle-eq-tick")
	before, _ := os.ReadFile(cache)
	mst, _ := os.Stat(marker)
	// No transcript_path: quality_cache would search the session file by id.
	b, _ := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Bash", "session_id": "eq-tick",
		"tool_use_id": "toolu_eq_1", "tool_input": map[string]any{"command": "ls"},
		"tool_response": map[string]any{"stdout": "a\nb\n", "stderr": "", "interrupted": false, "isImage": false}})
	var out, errb bytes.Buffer
	if !ptNativeTo(b, time.Now(), &out, &errb) {
		t.Fatalf("handed off: %q", ptWhy)
	}
	after, _ := os.ReadFile(cache)
	if !bytes.Equal(before, after) || out.Len() != 0 {
		t.Errorf("a dropped tick wrote: cache %s stdout %q", after, out.String())
	}
	if st, _ := os.Stat(marker); !st.ModTime().Equal(mst.ModTime()) {
		t.Error("a dropped tick touched the marker")
	}
	// The next call (the marker is still old) plans the tick up front and
	// hands it off.
	ptQLateNow = time.Now
	var out2 bytes.Buffer
	old := time.Now().Add(10 * time.Second)
	if ptNativeTo(b, old, &out2, &errb) {
		t.Error("the due call after a dropped tick was answered natively")
	}
}

// A marker this port cannot judge keeps handing off, with its own reason.
func TestPtQualityMarginOtherMarkerHandsOff(t *testing.T) {
	_, transcript := ptQTickHome(t, ptQMarginLines, 117*time.Second)
	b, _ := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Bash", "session_id": "eq-tick",
		"tool_use_id": "toolu_eq_1", "transcript_path": transcript + ".",
		"tool_input":    map[string]any{"command": "ls"},
		"tool_response": map[string]any{"stdout": "a\nb\n", "stderr": "", "interrupted": false, "isImage": false}})
	var out, errb bytes.Buffer
	if ptNativeTo(b, time.Now(), &out, &errb) {
		t.Fatal("an unjudgeable marker was answered natively")
	}
	if !strings.Contains(ptWhy, "quality_due") {
		t.Errorf("reason %q", ptWhy)
	}
}
