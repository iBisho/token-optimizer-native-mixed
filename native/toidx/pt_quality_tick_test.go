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

// ptQTickHome builds a home with a transcript under the session-log root, an
// old quality cache and an old throttle marker for session eq-tick.
func ptQTickHome(t *testing.T, lines []string, age time.Duration) (home, transcript string) {
	t.Helper()
	home = t.TempDir()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "skills", "token-optimizer", "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "skills", "token-optimizer", "scripts", "measure.py"), []byte("#"), 0o644); err != nil {
		t.Fatal(err)
	}
	goldenEnv(t, home, root, nil)
	ptPluginRoot = root
	proj := filepath.Join(home, ".claude", "projects", "proj")
	qdir := filepath.Join(home, ".claude", "token-optimizer")
	for _, d := range []string{proj, qdir, filepath.Join(home, "snap")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	transcript = filepath.Join(proj, "eq-tick.jsonl")
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	for _, f := range []string{filepath.Join(qdir, "quality-cache-eq-tick.json"), filepath.Join(qdir, ".quality-cache-throttle-eq-tick")} {
		body := "{\"score\": 90}"
		if strings.HasPrefix(filepath.Base(f), ".") {
			body = ""
		}
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(f, at, at)
	}
	return home, transcript
}

func ptQTickPayload(transcript string) []byte {
	b, _ := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Bash", "session_id": "eq-tick",
		"tool_use_id": "toolu_eq_1", "transcript_path": transcript, "tool_input": map[string]any{"command": "ls"},
		"tool_response": map[string]any{"stdout": "a\nb\n", "stderr": "", "interrupted": false, "isImage": false}})
	return b
}

func TestPtQualityTickRunsNatively(t *testing.T) {
	lines := []string{
		`{"type":"user","timestamp":"2026-11-30T10:00:00.000Z","message":{"content":"run the build"}}`,
		`{"type":"assistant","timestamp":"2026-11-30T10:00:05.000Z","message":{"model":"claude-opus-5-5","content":[{"type":"text","text":"Running it now."}],` +
			`"usage":{"input_tokens":1200,"cache_read_input_tokens":8000,"cache_creation_input_tokens":0,"output_tokens":50}}}`,
	}
	home, transcript := ptQTickHome(t, lines, 300*time.Second)
	var out, errb bytes.Buffer
	if !ptNativeTo(ptQTickPayload(transcript), time.Now(), &out, &errb) {
		t.Fatalf("handed off: %q", ptWhy)
	}
	if out.Len() != 0 {
		t.Errorf("stdout %q", out.String())
	}
	qdir := filepath.Join(home, ".claude", "token-optimizer")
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
	if _, err := os.Stat(filepath.Join(qdir, "checkpoints")); err == nil {
		t.Error("a short session took a checkpoint")
	}
	// The marker is young now: the second tick is the idle fast path.
	var out2 bytes.Buffer
	before, _ := os.ReadFile(filepath.Join(qdir, "quality-cache-eq-tick.json"))
	if !ptNativeTo(ptQTickPayload(transcript), time.Now(), &out2, &errb) {
		t.Fatalf("second call handed off: %q", ptWhy)
	}
	after, _ := os.ReadFile(filepath.Join(qdir, "quality-cache-eq-tick.json"))
	if !bytes.Equal(before, after) {
		t.Error("a throttled tick rewrote the cache")
	}
}

func TestPtQualityTickProgressiveCheckpointNatively(t *testing.T) {
	lines := []string{
		`{"type":"user","timestamp":"2026-11-30T10:00:00.000Z","message":{"content":"port the parser"}}`,
		`{"type":"assistant","timestamp":"2026-11-30T10:00:05.000Z","message":{"model":"claude-opus-5-5","content":[{"type":"text","text":"We decided to use Go because it is faster."}],` +
			`"usage":{"input_tokens":150000,"cache_read_input_tokens":60000,"cache_creation_input_tokens":0,"output_tokens":200}}}`,
	}
	home, transcript := ptQTickHome(t, lines, 300*time.Second)
	var out, errb bytes.Buffer
	if !ptNativeTo(ptQTickPayload(transcript), time.Now(), &out, &errb) {
		t.Fatalf("handed off: %q", ptWhy)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".claude", "token-optimizer", "checkpoints"))
	if err != nil {
		t.Fatalf("no checkpoint directory: %v (stderr %q)", err, errb.String())
	}
	var md bool
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), ".md") && strings.Contains(en.Name(), "-progressive-20") {
			md = true
		}
	}
	if !md || len(entries) != 2 {
		t.Errorf("checkpoint files: %v", entries)
	}
	cache, _ := os.ReadFile(filepath.Join(home, ".claude", "token-optimizer", "quality-cache-eq-tick.json"))
	if !strings.Contains(string(cache), `"last_checkpoint_trigger": "progressive-20"`) {
		t.Errorf("cache without the checkpoint metadata: %s", cache)
	}
	// A redaction status file is written by the first redaction of the process.
	if _, err := os.Stat(filepath.Join(home, ".claude", "token-optimizer", "redact-patterns-status.json")); err != nil {
		t.Errorf("redaction status file: %v", err)
	}
}
