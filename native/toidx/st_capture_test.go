package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stStopCheckpoints lists the Stop checkpoint files of the fixture home.
func stStopCheckpoints(t *testing.T, e *ptQEnv) (md []string) {
	t.Helper()
	entries, _ := os.ReadDir(e.checkpointDir())
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), "-stop.md") {
			md = append(md, filepath.Join(e.checkpointDir(), en.Name()))
		}
	}
	return md
}

// A cold quality cache is scored from the transcript natively (it used to hand
// the whole hook to Python): the checkpoint, its sidecar and the flush spawn.
func TestStStopColdCacheCaptureNatively(t *testing.T) {
	f := newStFixture(t)
	transcript := stTranscript(t, f)
	payload := `{"hook_event_name": "Stop", "session_id": "sess-abcdef-1234", "transcript_path": ` + pyDumps(transcript, true, false) + `}`
	if !f.run(payload) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	e, _ := ptQualityEnvLive(time.Now())
	md := stStopCheckpoints(t, e)
	if len(md) != 1 {
		t.Fatalf("checkpoints: %v", md)
	}
	body := string(mustRead(t, md[0]))
	if !strings.Contains(body, " | Trigger: stop") || !strings.Contains(body, "- C:/x/a.go [modified]") {
		t.Errorf("checkpoint %q", body)
	}
	if !isFileFollow(strings.TrimSuffix(md[0], ".md") + ".json") {
		t.Error("no sidecar")
	}
	if len(f.spawned) != 1 {
		t.Errorf("spawns %v", f.spawned)
	}
	// a quality block comes from the transcript's own score
	if !strings.Contains(body, "Quality: ") {
		t.Errorf("no quality score from the cold parse: %q", body)
	}
}

// A transcript that does not exist yet takes the placeholder checkpoint
// (Path.resolve() accepts a missing file) instead of handing the hook off.
func TestStStopMissingTranscriptPlaceholder(t *testing.T) {
	f := newStFixture(t)
	missing := filepath.Join(f.claude, "projects", "proj1", "not-yet-here.jsonl")
	if err := os.MkdirAll(filepath.Dir(missing), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := `{"hook_event_name": "Stop", "session_id": "sess-abcdef-1234", "transcript_path": ` + pyDumps(missing, true, false) + `}`
	if !f.run(payload) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	e, _ := ptQualityEnvLive(time.Now())
	md := stStopCheckpoints(t, e)
	if len(md) != 1 {
		t.Fatalf("checkpoints: %v", md)
	}
	body := strings.ReplaceAll(string(mustRead(t, md[0])), "\r\n", "\n") // text-mode write on Windows
	if !strings.Contains(body, " | Trigger: stop | Note: No transcript data available\n") || !strings.HasPrefix(filepath.Base(md[0]), "sess-abcdef-1234-") {
		t.Errorf("placeholder %q (%s)", body, md[0])
	}
	if len(f.spawned) != 1 {
		t.Errorf("spawns %v", f.spawned)
	}
}

func TestPtQResolveMissingKeepsTheMissingTail(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := ptQResolveMissing(filepath.Join(dir, "a", "b", "c.jsonl"))
	if want := filepath.Join(real, "a", "b", "c.jsonl"); got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

// A cache file without a score is as cold as no cache file.
func TestStStopCacheWithoutScoreIsCold(t *testing.T) {
	f := newStFixture(t)
	transcript := stTranscript(t, f)
	e, _ := ptQualityEnvLive(time.Now())
	cachePath := e.cachePathFor(transcript)
	if !ptQWriteQualityCache(e.cacheDir, cachePath, e.throttleMarkerFor(cachePath), ptQRecOf(t, `{"grade":"C","measured":true}`)) {
		t.Fatal("cache write")
	}
	payload := `{"hook_event_name": "Stop", "session_id": "sess-abcdef-1234", "transcript_path": ` + pyDumps(transcript, true, false) + `}`
	if !f.run(payload) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	if md := stStopCheckpoints(t, e); len(md) != 1 {
		t.Fatalf("checkpoints: %v", md)
	}
}
