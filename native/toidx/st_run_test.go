package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stFixture struct {
	t        *testing.T
	home     string
	claude   string
	snap     string
	plan     hookPlan
	spawned  [][]string
	spawnEnv [][]string
	spawnOK  bool
}

func newStFixture(t *testing.T) *stFixture {
	t.Helper()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	plugin := filepath.Join(tmp, "plugin")
	scripts := filepath.Join(plugin, "skills", "token-optimizer", "scripts")
	for _, d := range []string{home, scripts} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(scripts, "measure.py"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "TOKEN_OPTIMIZER") || strings.HasPrefix(k, "CLAUDE") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	snap := filepath.Join(tmp, "snap")
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	f := &stFixture{t: t, home: home, claude: filepath.Join(home, ".claude"), snap: snap, spawnOK: true}
	root, _ := ptResolveExisting(plugin)
	f.plan = hookPlan{kind: planFast, root: root, env: []string{"PATH=x", "TOKEN_OPTIMIZER_RUNTIME=claude", "PYTHONUTF8=1"}}
	old, oldSpawn := ptPluginRoot, stSpawn
	ptPluginRoot = root
	stSpawn = func(argv, env []string, cwd string) bool {
		f.spawned = append(f.spawned, argv)
		f.spawnEnv = append(f.spawnEnv, env)
		return f.spawnOK
	}
	t.Cleanup(func() { ptPluginRoot, stSpawn, ptWhy = old, oldSpawn, "" })
	ptWhy = ""
	return f
}

func (f *stFixture) run(payload string) bool {
	f.t.Helper()
	ptWhy = ""
	return stNativeTo([]byte(payload), `C:\Python312\python.exe`, f.plan, time.Now(), io.Discard)
}

func (f *stFixture) status() string {
	b, err := os.ReadFile(filepath.Join(f.claude, "token-optimizer", "hook-status.json"))
	if err != nil {
		f.t.Fatalf("hook-status.json: %v", err)
	}
	return string(b)
}

func TestStSessionEnd(t *testing.T) {
	f := newStFixture(t)
	if !f.run(`{"hook_event_name": "SessionEnd", "session_id": "s-1", "transcript_path": "x", "reason": "other"}`) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	st := f.status()
	if !strings.HasPrefix(st, "{\r\n  \"stop_payload\": {\r\n    \"at\": \"") || !strings.HasSuffix(st, "\",\r\n    \"result\": \"stdin fields: 4; session_id=yes; transcript_path=yes\"\r\n  }\r\n}") {
		t.Errorf("hook-status.json %q", st)
	}
	sum := sha256.Sum256([]byte("s-1"))
	marker := filepath.Join(f.snap, "kw2-ended-"+hex.EncodeToString(sum[:]))
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("marker: %v", err)
	}
	if !strings.Contains(string(b), ".") || len(b) < 12 {
		t.Errorf("marker content %q", b)
	}
	if len(f.spawned) != 1 {
		t.Fatalf("spawns: %v", f.spawned)
	}
	got := strings.Join(f.spawned[0][2:], " ")
	if got != "session-end-flush-worker --trigger end --defer" || filepath.Base(f.spawned[0][1]) != "measure.py" {
		t.Errorf("argv %q", f.spawned[0])
	}
	found := false
	for _, kv := range f.spawnEnv[0] {
		if kv == "TOKEN_OPTIMIZER_RUNTIME=claude" {
			found = true
		}
	}
	if !found {
		t.Errorf("env %v", f.spawnEnv[0])
	}
}

func TestStSessionEndBusyLock(t *testing.T) {
	f := newStFixture(t)
	if err := os.MkdirAll(f.snap, 0o777); err != nil {
		t.Fatal(err)
	}
	held, release := stStateLock(f.snap)
	if !held {
		t.Skip("cannot take the state lock here")
	}
	defer release()
	// a second handle of the same process conflicts on Windows (LockFileEx is per handle)
	if !f.run(`{"hook_event_name": "sessionend", "session_id": "s-2"}`) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	entries, _ := os.ReadDir(filepath.Join(f.snap, "kw2-ends"))
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "kw2-ended-") || len(strings.Split(entries[0].Name(), ".")) != 2 {
		t.Errorf("event files: %v", entries)
	}
}

func TestStSessionEndNoSession(t *testing.T) {
	f := newStFixture(t)
	if !f.run(`{"hook_event_name": "SessionEnd"}`) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	if !strings.Contains(f.status(), "stdin fields: 1; session_id=no; transcript_path=no") {
		t.Errorf("status %q", f.status())
	}
	if entries, _ := os.ReadDir(f.snap); len(entries) != 0 {
		t.Errorf("snapshot files: %v", entries)
	}
	if len(f.spawned) != 1 {
		t.Errorf("spawns %v", f.spawned)
	}
}

func TestStStatusMerge(t *testing.T) {
	f := newStFixture(t)
	p := filepath.Join(f.claude, "token-optimizer", "hook-status.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{\r\n  \"stop_flush\": {\"at\": \"x\", \"result\": \"ran\"},\r\n  \"stop_payload\": 5\r\n}"), 0o666); err != nil {
		t.Fatal(err)
	}
	if !f.run(`{"hook_event_name": "SessionEnd", "session_id": "s"}`) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	st := f.status()
	if !strings.HasPrefix(st, "{\r\n  \"stop_flush\": {\r\n    \"at\": \"x\",\r\n    \"result\": \"ran\"\r\n  },\r\n  \"stop_payload\": {\r\n") {
		t.Errorf("merge keeps order and replaces in place: %q", st)
	}
	// unreadable content starts over
	for _, bad := range []string{"{not json", "[1, 2]", "\xff\xfe"} {
		_ = os.WriteFile(p, []byte(bad), 0o666)
		if !f.run(`{"hook_event_name": "SessionEnd"}`) || strings.Count(f.status(), "stop_payload") != 1 || strings.Contains(f.status(), "stop_flush") {
			t.Errorf("bad content %q: %q", bad, f.status())
		}
	}
	// json this port cannot judge hands off
	_ = os.WriteFile(p, []byte(`{"a": "\ud800"}`), 0o666)
	if f.run(`{"hook_event_name": "SessionEnd"}`) {
		t.Error("a lone surrogate must hand off")
	}
}

func TestStHandOff(t *testing.T) {
	f := newStFixture(t)
	for name, payload := range map[string]string{
		"stop without identity":   `{"hook_event_name": "Stop"}`,
		"stop without transcript": `{"hook_event_name": "Stop", "session_id": "s"}`,
		"stop non-str session":    `{"hook_event_name": "Stop", "session_id": 5, "transcript_path": "t"}`,
		"empty payload":           ``,
		"event is a list":         `{"hook_event_name": ["x"]}`,
		"not an object":           `[1]`,
	} {
		if f.run(payload) {
			t.Errorf("%s: answered natively", name)
		}
	}
	if len(f.spawned) != 0 {
		t.Errorf("spawned %v", f.spawned)
	}
	if _, err := os.Stat(filepath.Join(f.claude, "token-optimizer", "hook-status.json")); err == nil {
		t.Error("a handed-off call wrote the status file")
	}
}

func stTranscript(t *testing.T, f *stFixture) string {
	t.Helper()
	proj := filepath.Join(f.claude, "projects", "proj1")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(proj, "sess-abcdef-1234.jsonl")
	lines := []string{
		`{"type":"user","uuid":"u1","message":{"content":"Port the stop hook. You must keep output identical."}}`,
		`{"type":"assistant","uuid":"a1","message":{"content":[{"type":"text","text":"I decided to port it because speed matters."},` +
			`{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"C:/x/a.go"}}]}}`,
		`{"type":"user","uuid":"u2","message":{"content":"Now run the tests please"}}`,
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resolved, ok := ptResolveExisting(transcript)
	if !ok {
		t.Fatal("resolve")
	}
	return resolved
}

func TestStStopCapture(t *testing.T) {
	f := newStFixture(t)
	transcript := stTranscript(t, f)
	payload := `{"hook_event_name": "Stop", "session_id": "sess-abcdef-1234", "transcript_path": ` + pyDumps(transcript, true, false) + `, "cwd": "C:\\x"}`
	// a cold quality cache: compact_capture would parse the transcript
	if f.run(payload) {
		t.Fatal("a cold quality cache must hand off")
	}
	if !strings.HasPrefix(ptWhy, "capture_cold") {
		t.Errorf("reason %q", ptWhy)
	}
	e, _ := ptQualityEnvLive(time.Now())
	cachePath := e.cachePathFor(transcript)
	result := ptQRecOf(t, `{"score":60.5,"grade":"C","measured":true,"model":"opus","topic":"ports",
	  "fill_pct":45.0,"model_context_window":1000000,
	  "signals":{"a":90.0,"b":12},
	  "breakdown":{"context_fill_degradation":{"fill_pct":45.0,"model_context_window":1000000}}}`)
	if !ptQWriteQualityCache(e.cacheDir, cachePath, e.throttleMarkerFor(cachePath), result) {
		t.Fatal("cache write")
	}
	if !f.run(payload) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	entries, _ := os.ReadDir(e.checkpointDir())
	var md string
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), "-stop.md") {
			md = en.Name()
		}
	}
	if md == "" || !strings.HasPrefix(md, "sess-abcdef-1234-") {
		t.Fatalf("checkpoint files: %v", entries)
	}
	body := string(mustRead(t, filepath.Join(e.checkpointDir(), md)))
	if !strings.Contains(body, " | Trigger: stop | Fill: 45% | Quality: 60.5") || !strings.Contains(body, "- C:/x/a.go [modified]") {
		t.Errorf("checkpoint %q", body)
	}
	if len(f.spawned) != 1 {
		t.Fatalf("spawns %v", f.spawned)
	}
	want := "session-end-flush-worker --trigger stop --quiet --defer --session-id sess-abcdef-1234 --transcript-path " + transcript
	if got := strings.Join(f.spawned[0][2:], " "); got != want {
		t.Errorf("argv %q", got)
	}
	if !strings.Contains(f.status(), "session_id=yes; transcript_path=yes") {
		t.Errorf("status %q", f.status())
	}
	// the sidecar and the redaction status file (the first redaction of the process)
	if !isFileFollow(filepath.Join(e.checkpointDir(), strings.TrimSuffix(md, ".md")+".json")) {
		t.Error("no sidecar")
	}
	if !isFileFollow(filepath.Join(f.claude, "token-optimizer", "redact-patterns-status.json")) {
		t.Error("no redaction status file")
	}
}

func TestStStopTranscriptOutsideProjects(t *testing.T) {
	f := newStFixture(t)
	outside := filepath.Join(t.TempDir(), "x.jsonl")
	_ = os.WriteFile(outside, []byte("{}\n"), 0o644)
	if !f.run(`{"hook_event_name": "Stop", "session_id": "s", "transcript_path": ` + pyDumps(outside, true, false) + `}`) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	if entries, _ := os.ReadDir(filepath.Join(f.claude, "token-optimizer", "checkpoints")); len(entries) != 0 {
		t.Errorf("checkpoint from outside the projects dir: %v", entries)
	}
	if len(f.spawned) != 1 || !strings.Contains(strings.Join(f.spawned[0], " "), "--transcript-path "+outside) {
		t.Errorf("the flush still starts: %v", f.spawned)
	}
}

func TestStSpawnFailureLogged(t *testing.T) {
	f := newStFixture(t)
	f.spawnOK = false
	if !f.run(`{"hook_event_name": "SessionEnd", "session_id": "s"}`) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	if b, err := os.ReadFile(filepath.Join(f.snap, "logs", "spawn-failures.log")); err != nil || !strings.HasSuffix(string(b), " session-end flush spawn failed\r\n") {
		t.Errorf("log %q %v", b, err)
	}
}

func TestStPins(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	pins := stPins()
	if len(pins) < len(stOwnPins)+10 {
		t.Errorf("engine pins missing: %d", len(pins))
	}
	for _, p := range pins {
		blob, ok := cachedBlobID(filepath.Join(root, filepath.FromSlash(p.rel)))
		if !ok || blob != p.blob {
			t.Errorf("%s: blob %s, pinned %s: re-check native/toidx/st_run.go against it, then update the pin", p.rel, blob, p.blob)
		}
	}
}

func TestStEligibleAndSessionEnd(t *testing.T) {
	if !stEligible(stScriptRel, nil) || stEligible(stScriptRel, []string{"x"}) || stEligible("hooks/other.py", nil) {
		t.Error("eligibility")
	}
	for in, want := range map[string]bool{"SessionEnd": true, " sessionend\n": true, "SESSIONEND": true, "Stop": false, "": false,
		"sessionEnd2": false, "session\u212aend": false} {
		if got := stIsSessionEnd(in); got != want {
			t.Errorf("%q: %v", in, got)
		}
	}
}
