package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const pfTestCache = `{"score":60.5,"grade":"C","measured":true,"model":"opus","topic":"ports",
  "fill_pct":45.0,"model_context_window":1000000,
  "breakdown":{"context_fill_degradation":{"fill_pct":45.0,"model_context_window":1000000}}}`

func (f *stFixture) fanout(payload string) bool {
	f.t.Helper()
	ptWhy = ""
	return pfNativeTo([]byte(payload), time.Now())
}

func (f *stFixture) checkpoints() []string {
	e, _ := ptQualityEnvLive(time.Now())
	entries, _ := os.ReadDir(e.checkpointDir())
	var out []string
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), "-milestone-pre-fanout.md") {
			out = append(out, en.Name())
		}
	}
	return out
}

func (f *stFixture) seedCache(transcript, text string) (string, *ptQEnv) {
	f.t.Helper()
	e, _ := ptQualityEnvLive(time.Now())
	cachePath := e.cachePathFor(transcript)
	if !ptQWriteQualityCache(e.cacheDir, cachePath, e.throttleMarkerFor(cachePath), ptQRecOf(f.t, text)) {
		f.t.Fatal("cache write")
	}
	return cachePath, e
}

func TestPfCapture(t *testing.T) {
	f := newStFixture(t)
	transcript := stTranscript(t, f)
	cachePath, e := f.seedCache(transcript, pfTestCache)
	payload := `{"session_id": "sess-abcdef-1234", "hook_event_name": "PreToolUse", "tool_name": "Agent"}`
	if !f.fanout(payload) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	cps := f.checkpoints()
	if len(cps) != 1 || !strings.HasPrefix(cps[0], "sess-abcdef-1234-") {
		t.Fatalf("checkpoints %v", cps)
	}
	body := string(mustRead(t, filepath.Join(e.checkpointDir(), cps[0])))
	if !strings.Contains(body, " | Trigger: milestone-pre-fanout | Fill: 45% | Quality: 60.5") {
		t.Errorf("checkpoint %q", body)
	}
	v, err := pyJSONLoads(string(mustRead(t, cachePath)))
	if err != nil {
		t.Fatal(err)
	}
	c := v.(pyObj)
	if got := pyDumps(ptQGet(c, "milestones_captured", nil), true, false); got != `["pre-fanout"]` {
		t.Errorf("milestones_captured %s", got)
	}
	hist, _ := ptQGet(c, "milestone_history", nil).([]any)
	if len(hist) != 1 {
		t.Fatalf("history %v", hist)
	}
	if tr, _ := pyObjGet(hist[0].(pyObj), "trigger"); tr != "milestone-pre-fanout" {
		t.Errorf("history %v", hist[0])
	}
	if got, _ := ptQGet(c, "last_checkpoint_trigger", nil).(string); got != "milestone-pre-fanout" {
		t.Errorf("last_checkpoint_trigger %q", got)
	}
	if p, _ := ptQGet(c, "last_checkpoint_path", nil).(string); !strings.HasSuffix(p, cps[0]) {
		t.Errorf("last_checkpoint_path %q", p)
	}
	if got := pyDumps(ptQGet(c, "last_checkpoint_fill_pct", nil), true, false); got != "45.0" {
		t.Errorf("fill %s", got)
	}
	if got := pyDumps(ptQGet(c, "last_checkpoint_quality_score", nil), true, false); got != "60.5" {
		t.Errorf("score %s", got)
	}
	// a second Agent call: the cooldown (and the milestone) keep it from capturing again
	if !f.fanout(payload) || len(f.checkpoints()) != 1 {
		t.Errorf("second call: %v", f.checkpoints())
	}
}

// A session without a quality cache is scored from its transcript (the cold
// branch of compact_capture) and the cache starts from {"score": None, "fill_pct": None}.
func TestPfColdCache(t *testing.T) {
	f := newStFixture(t)
	transcript := stTranscript(t, f)
	if !f.fanout(`{"session_id": "sess-abcdef-1234"}`) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	cps := f.checkpoints()
	if len(cps) != 1 {
		t.Fatalf("checkpoints %v", cps)
	}
	e, _ := ptQualityEnvLive(time.Now())
	body := string(mustRead(t, filepath.Join(e.checkpointDir(), cps[0])))
	if !strings.Contains(body, " | Trigger: milestone-pre-fanout | Fill: ") || !strings.Contains(body, " | Quality: ") {
		t.Errorf("checkpoint %q", body)
	}
	side := string(mustRead(t, filepath.Join(e.checkpointDir(), strings.TrimSuffix(cps[0], ".md")+".json")))
	if !strings.Contains(side, `"quality": {`) || !strings.Contains(side, `"total_messages": 3`) {
		t.Errorf("sidecar without the scored quality block: %.300s", side)
	}
	c := ptQReadQualityCache(e.cachePathFor(transcript))
	if len(c) < 2 || c[0].k != "score" || c[1].k != "fill_pct" || c[0].v != nil {
		t.Errorf("cache keys %v", c)
	}
	if got := pyDumps(ptQGet(c, "milestones_captured", nil), true, false); got != `["pre-fanout"]` {
		t.Errorf("milestones_captured %s", got)
	}
}

func TestPfMilestoneTakenAndCooldown(t *testing.T) {
	f := newStFixture(t)
	transcript := stTranscript(t, f)
	// already captured, no cooldown running
	f.seedCache(transcript, `{"score":60.5,"fill_pct":45.0,"milestones_captured":["pre-fanout","x"]}`)
	if !f.fanout(`{"session_id": "sess-abcdef-1234"}`) || len(f.checkpoints()) != 0 {
		t.Errorf("milestone taken: %v", f.checkpoints())
	}
	// cooldown running
	f.seedCache(transcript, `{"score":60.5,"fill_pct":45.0,"last_checkpoint_epoch":`+pyFloatStr(float64(time.Now().Unix()))+`}`)
	if !f.fanout(`{"session_id": "sess-abcdef-1234"}`) || len(f.checkpoints()) != 0 {
		t.Errorf("cooldown: %v", f.checkpoints())
	}
}

func TestPfNoTranscript(t *testing.T) {
	f := newStFixture(t)
	if !f.fanout(`{"session_id": "sess-abcdef-1234"}`) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	if !f.fanout(`{}`) || !f.fanout(`{"session_id": null}`) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	if len(f.checkpoints()) != 0 {
		t.Error("a capture without a transcript")
	}
}

func TestPfNewestTranscriptFallback(t *testing.T) {
	f := newStFixture(t)
	older := stTranscript(t, f) // sess-abcdef-1234.jsonl
	proj := filepath.Join(f.claude, "projects", "proj2")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	newer := filepath.Join(proj, "other-sess-9999.JSONL") // glob("*.jsonl") is case-insensitive on Windows
	if err := os.WriteFile(newer, []byte(strings.Join([]string{
		`{"type":"user","uuid":"u1","message":{"content":"Another session"}}`,
		`{"type":"assistant","uuid":"a1","message":{"content":[{"type":"text","text":"Fine."}]}}`}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(older, past, past)
	_, e := f.seedCache(newer, pfTestCache)
	// an id nobody has: the newest transcript is the session
	if !f.fanout(`{"session_id": "no-such-session"}`) {
		t.Fatalf("handed off: %s", ptWhy)
	}
	cps := f.checkpoints()
	// quirk: the checkpoint is named after the payload's id, the cache is the other session's
	if len(cps) != 1 || !strings.HasPrefix(cps[0], "no-such-session-") {
		t.Fatalf("checkpoints %v in %s", cps, e.checkpointDir())
	}
}

func TestPfHandOffs(t *testing.T) {
	f := newStFixture(t)
	transcript := stTranscript(t, f)
	payload := `{"session_id": "sess-abcdef-1234"}`
	for name, cache := range map[string]string{
		"milestones list of numbers": `{"score":60.5,"fill_pct":45.0,"milestones_captured":[1]}`,
		"milestones null":            `{"score":60.5,"fill_pct":45.0,"milestones_captured":null}`,
		"milestones text":            `{"score":60.5,"fill_pct":45.0,"milestones_captured":"x"}`,
		"history text":               `{"score":60.5,"fill_pct":45.0,"milestone_history":"x"}`,
		"fill text":                  `{"score":60.5,"fill_pct":"high"}`,
	} {
		f.seedCache(transcript, cache)
		if f.fanout(payload) {
			t.Errorf("%s: answered natively", name)
		}
		if len(f.checkpoints()) != 0 {
			t.Errorf("%s: a handed-off call wrote a checkpoint", name)
		}
	}
	e, _ := ptQualityEnvLive(time.Now())
	if err := os.WriteFile(e.cachePathFor(transcript), []byte("[1]"), 0o666); err != nil {
		t.Fatal(err)
	}
	if f.fanout(payload) {
		t.Error("a cache that is a list: answered natively")
	}
	f.seedCache(transcript, pfTestCache)
	for name, p := range map[string]string{
		"not an object":     `[1]`,
		"session id number": `{"session_id": 5}`,
	} {
		if f.fanout(p) {
			t.Errorf("%s: answered natively", name)
		}
	}
}

func TestPfSameMtimeHandsOff(t *testing.T) {
	f := newStFixture(t)
	a := stTranscript(t, f)
	b := filepath.Join(filepath.Dir(a), "second-sess-0001.jsonl")
	if err := os.WriteFile(b, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	_ = os.Chtimes(a, at, at)
	_ = os.Chtimes(b, at, at)
	if f.fanout(`{}`) || !strings.HasPrefix(ptWhy, "capture_") {
		t.Errorf("equal mtimes: reason %q", ptWhy)
	}
}

func TestPfBudgetSeconds(t *testing.T) {
	for env, want := range map[string]float64{"": 2, "500": 0.5, "x": 2, " 1500 ": 1.5, "0": -1, "-5": -1} {
		t.Setenv("TOKEN_OPTIMIZER_HOOK_BUDGET_MS", env)
		got, on := pfBudgetSeconds()
		if want < 0 {
			if on {
				t.Errorf("%q: budget on", env)
			}
		} else if !on || got != want {
			t.Errorf("%q: %v %v", env, got, on)
		}
	}
}

func TestPfPins(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	pins := pfPins()
	if len(pins) < len(pfOwnPins)+10 {
		t.Errorf("engine pins missing: %d", len(pins))
	}
	for _, p := range pins {
		blob, ok := cachedBlobID(filepath.Join(root, filepath.FromSlash(p.rel)))
		if !ok || blob != p.blob {
			t.Errorf("%s: blob %s, pinned %s: re-check native/toidx/pf_run.go against it, then update the pin", p.rel, blob, p.blob)
		}
	}
}

func TestPfEligible(t *testing.T) {
	ok := []string{"checkpoint-trigger", "--milestone", "pre-fanout", "--quiet"}
	if !pfEligible(pfScriptRel, ok) || pfEligible("hooks/other.py", ok) ||
		pfEligible(pfScriptRel, []string{"checkpoint-trigger", "--milestone", "pre-fanout"}) ||
		pfEligible(pfScriptRel, []string{"checkpoint-trigger", "--milestone", "other", "--quiet"}) {
		t.Error("eligibility")
	}
}
