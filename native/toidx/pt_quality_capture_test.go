package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ptQCaptureFixture(t *testing.T) (*ptQEnv, *ptQCachePlan) {
	t.Helper()
	e := newPtQTestEnv(t, nil)
	e.skipRedactGuard = true
	proj := filepath.Join(e.claudeDir, "projects", "proj1")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(proj, "sess-abcdef-1234.jsonl")
	lines := []string{
		`{"type":"user","uuid":"u1","message":{"content":"Port the quality tick. You must keep output identical."}}`,
		`{"type":"assistant","uuid":"a1","message":{"content":[{"type":"text","text":"I decided to port it because speed matters."},` +
			`{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"C:/x/a.go"}}]}}`,
		`{"type":"user","uuid":"u2","message":{"content":"Now run the tests please"}}`,
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(transcript)
	if err != nil {
		t.Fatal(err)
	}
	cachePath := e.cachePathFor(resolved)
	result := ptQRecOf(t, `{"score":60.5,"grade":"C","measured":true,"model":"opus","topic":"ports",
	  "fill_pct":45.0,"model_context_window":1000000,
	  "signals":{"a":90.0,"b":12},
	  "breakdown":{"context_fill_degradation":{"fill_pct":45.0,"model_context_window":1000000}}}`)
	if !ptQWriteQualityCache(e.cacheDir, cachePath, e.throttleMarkerFor(cachePath), result) {
		t.Fatal("cache write")
	}
	return e, &ptQCachePlan{cachePath: cachePath, markerPath: e.throttleMarkerFor(cachePath), filepath: resolved,
		sessionID: "sess-abcdef-1234", qd: &ptQualityData{}, result: result}
}

func TestPtQualityTickCheckpointsProgressive(t *testing.T) {
	e, p := ptQCaptureFixture(t)
	if _, ok := ptQTry(func() bool { e.tickCheckpoints(p, p.result, p.result, true); return true }); !ok {
		t.Fatal("dry run handed off")
	}
	if entries, _ := os.ReadDir(e.checkpointDir()); len(entries) != 0 {
		t.Fatalf("dry run wrote %d files", len(entries))
	}
	before, _ := os.ReadFile(p.cachePath)

	e.tickCheckpoints(p, p.result, p.result, false)

	entries, err := os.ReadDir(e.checkpointDir())
	if err != nil {
		t.Fatal(err)
	}
	var md, js string
	for _, en := range entries {
		switch {
		case strings.HasSuffix(en.Name(), "-progressive-35.md"):
			md = en.Name()
		case strings.HasSuffix(en.Name(), "-progressive-35.json"):
			js = en.Name()
		}
	}
	if md == "" || js == "" || len(entries) != 2 {
		t.Fatalf("checkpoint files: %v", entries)
	}
	if !strings.HasPrefix(md, "sess-abcdef-1234-") || !strings.Contains(md, "-u") {
		t.Errorf("name %q", md)
	}
	body, _ := os.ReadFile(filepath.Join(e.checkpointDir(), md))
	text := string(body)
	if !strings.HasPrefix(text, "# Session State Checkpoint\r\nGenerated: ") ||
		!strings.Contains(text, " | Trigger: progressive-35 | Fill: 45% | Quality: 60.5") || !strings.Contains(text, "\r\n\r\n## Current direction") {
		t.Errorf("header: %q", text)
	}
	for _, want := range []string{"## Current direction\r\n- Port the quality tick. You must keep output identical.\r\n- Now run the tests please",
		"## User Constraints\r\n- You must keep output identical.",
		"## Modified Files\r\n- C:/x/a.go [modified]", "## Key Decisions\r\n- I decided to port it because speed matters",
		"## Context Quality\r\n- Score: C (60.5/100) | Fill: 45% (1M window) | Model: opus"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	side, _ := os.ReadFile(filepath.Join(e.checkpointDir(), js))
	sc, err := pyJSONLoads(string(side))
	if err != nil {
		t.Fatalf("sidecar: %v", err)
	}
	so := sc.(pyObj)
	if ptQGet(so, "version", nil).(interface{ String() string }).String() != "2" || ptQGet(so, "trigger", nil) != "progressive-35" ||
		ptQGet(so, "session_id", nil) != "sess-abcdef-1234" {
		t.Errorf("sidecar: %s", side)
	}
	if !strings.Contains(string(side), "\r\n  \"version\": 2,") {
		t.Errorf("sidecar is not indent=2 CRLF: %q", string(side)[:80])
	}

	after, _ := os.ReadFile(p.cachePath)
	if string(after) == string(before) {
		t.Fatal("cache not rewritten with the checkpoint metadata")
	}
	cache, _ := pyJSONLoads(string(after))
	co := cache.(pyObj)
	if got := pyDumps(ptQGet(co, "progressive_bands_captured", nil), true, false); got != "[20, 35]" {
		t.Errorf("bands: %s", got)
	}
	if ptQGet(co, "last_checkpoint_trigger", nil) != "progressive-35" ||
		pyDumps(ptQGet(co, "last_checkpoint_fill_pct", nil), true, false) != "45.0" ||
		pyDumps(ptQGet(co, "last_checkpoint_quality_score", nil), true, false) != "60.5" {
		t.Errorf("metadata: %s", after)
	}
	// The cooldown now blocks the quality checkpoint: a second run captures nothing.
	n := len(entries)
	e.tickCheckpoints(p, co, co, false)
	if entries2, _ := os.ReadDir(e.checkpointDir()); len(entries2) != n {
		t.Errorf("cooldown ignored: %d files", len(entries2))
	}
}

func TestPtQualityTickCheckpointsQualityAndMilestone(t *testing.T) {
	e, p := ptQCaptureFixture(t)
	t.Setenv("TOKEN_OPTIMIZER_PROGRESSIVE_CHECKPOINTS", "0")
	e.lookup = os.LookupEnv
	p.qd.Writes = []ptQFileOp{{Path: "a"}, {Path: "b"}, {Path: "c"}, {Path: "a"}}
	e.tickCheckpoints(p, p.result, p.result, false)
	entries, _ := os.ReadDir(e.checkpointDir())
	var names []string
	for _, en := range entries {
		names = append(names, en.Name())
	}
	joined := strings.Join(names, " ")
	if !strings.Contains(joined, "-quality-80.md") || strings.Contains(joined, "milestone") {
		t.Errorf("files: %s", joined)
	}
	cache, _ := pyJSONLoads(string(mustRead(t, p.cachePath)))
	co := cache.(pyObj)
	if got := pyDumps(ptQGet(co, "quality_thresholds_captured", nil), true, false); got != "[80]" {
		t.Errorf("thresholds: %s", got)
	}
	// Past the cooldown the milestone fires (the quality one fires first only
	// when a threshold is uncaptured and the score is below it: 60.5 < 70 too).
	co = pyObjSet(co, "last_checkpoint_epoch", int64(1))
	e.tickCheckpoints(p, co, co, false)
	cache, _ = pyJSONLoads(string(mustRead(t, p.cachePath)))
	co = cache.(pyObj)
	if got := pyDumps(ptQGet(co, "quality_thresholds_captured", nil), true, false); got != "[80, 70]" {
		t.Errorf("thresholds after: %s", got)
	}
}

func TestPtQualityConfineTranscriptPath(t *testing.T) {
	e, p := ptQCaptureFixture(t)
	if got, ok := e.confineTranscriptPath(p.filepath); !ok || !strings.EqualFold(got, p.filepath) {
		t.Errorf("inside projects: %q %v", got, ok)
	}
	outside := filepath.Join(t.TempDir(), "x.jsonl")
	_ = os.WriteFile(outside, []byte("{}\n"), 0o644)
	if got, ok := e.confineTranscriptPath(outside); ok {
		t.Errorf("outside projects accepted: %q", got)
	}
	// A transcript outside the session-log root is a forged hook input: no checkpoint.
	if got := e.compactCapture(ptQCaptureArgs{transcript: outside, sessionID: "abcdef-123", trigger: "quality-70"}, false); got != "" {
		t.Errorf("capture from outside projects: %q", got)
	}
	if ptQSanitizeTrigger("progressive-80") != "progressive-80" || ptQSanitizeTrigger("../x") != "auto" || ptQSanitizeTrigger("Bad") != "auto" {
		t.Error("sanitize trigger")
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
