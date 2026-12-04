package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ssQTry runs fn and returns the ptQFail reason ("" when it did not hand off).
func ssQTry(fn func()) (why string) {
	defer func() {
		if r := recover(); r != nil {
			u, ok := r.(ptQUnsure)
			if !ok {
				panic(r)
			}
			why = u.why
		}
	}()
	fn()
	return ""
}

// ssQCtx builds the runner context the step sees for payload.
func ssQCtx(t *testing.T, b *upsBox, payload string) *ssCtx {
	t.Helper()
	in, ok := ptParsePayload([]byte(payload))
	if !ok {
		t.Fatalf("payload %s", payload)
	}
	now := time.Now()
	e, live := ptQualityEnvLive(now)
	if !live {
		t.Fatal("no quality env")
	}
	return &ssCtx{in: in, now: now, interp: "python", plan: hookPlan{root: b.plugin}, home: e.claudeDir,
		snap: b.snap, env: e}
}

func newSSQBox(t *testing.T) *upsBox {
	t.Helper()
	b := newUPSBox(t)
	healed := 0
	old := ssQSelfHeal
	ssQSelfHeal = func(*ssCtx) { healed++ }
	t.Cleanup(func() { ssQSelfHeal = old })
	return b
}

func ssQPayload(sid, transcript string) string {
	return `{"hook_event_name": "SessionStart", "source": "resume", "session_id": "` + sid +
		`", "transcript_path": ` + pyDumps(transcript, true, false) + `}`
}

func ssQMarker(b *upsBox, sid string) string {
	return filepath.Join(b.cacheDir, "once-quality-cache-force-"+sid+".json")
}

func TestSsQualityForceBootstrapAndRefresh(t *testing.T) {
	b := newSSQBox(t)
	sid := "11111111-aaaa-bbbb-cccc-dddddddddddd"
	tp, cache := b.shortSession(t, sid, time.Second, time.Hour)
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	// Bootstrap: no cache yet.
	c := ssQCtx(t, b, ssQPayload(sid, tp))
	if why := ssQTry(func() { ssQualityForce(c) }); why != "" {
		t.Fatalf("bootstrap handed off: %s", why)
	}
	data, err := os.ReadFile(cache)
	if err != nil || !strings.Contains(string(data), `"total_messages": 2`) {
		t.Fatalf("bootstrap cache %s (%v)", data, err)
	}
	if !ptQExists(ssQMarker(b, sid)) {
		t.Error("once-marker not claimed after a score")
	}
	if !ptQExists(filepath.Join(b.cacheDir, ".quality-cache-throttle-"+sid)) {
		t.Error("throttle marker missing")
	}
	if c.out.Len() != 0 {
		t.Errorf("a short healthy session prints nothing: %q", c.out.String())
	}
	if ptQExists(strings.TrimSuffix(cache, ".json") + ".qlease") {
		lease, _ := os.ReadFile(strings.TrimSuffix(cache, ".json") + ".qlease")
		if !strings.Contains(string(lease), `"released":1`) {
			t.Errorf("lease not released: %s", lease)
		}
	}

	// Refresh: a young cache and an older transcript are recomputed anyway (force).
	b.shortSession(t, sid, time.Second, time.Hour)
	_ = os.Remove(ssQMarker(b, sid))
	before, _ := os.Stat(cache)
	c = ssQCtx(t, b, ssQPayload(sid, tp))
	if why := ssQTry(func() { ssQualityForce(c) }); why != "" {
		t.Fatalf("refresh handed off: %s", why)
	}
	after, _ := os.Stat(cache)
	if !after.ModTime().After(before.ModTime()) {
		t.Error("force did not rewrite a young cache")
	}
	if !ptQExists(ssQMarker(b, sid)) {
		t.Error("once-marker not claimed on refresh")
	}
}

func TestSsQualityForceNoTranscript(t *testing.T) {
	b := newSSQBox(t)
	sid := "22222222-aaaa-bbbb-cccc-dddddddddddd"
	tp := filepath.Join(b.claude, "projects", "proj", sid+".jsonl")
	c := ssQCtx(t, b, ssQPayload(sid, tp))
	if why := ssQTry(func() { ssQualityForce(c) }); why != "" {
		t.Fatalf("handed off: %s", why)
	}
	if ptQExists(filepath.Join(b.cacheDir, "quality-cache-"+sid+".json")) || ptQExists(ssQMarker(b, sid)) {
		t.Error("a missing transcript must write nothing")
	}
}

func TestSsQualityForcePayloadRefusals(t *testing.T) {
	b := newSSQBox(t)
	for name, payload := range map[string]string{
		"no transcript_path":   `{"session_id": "abcdef-1234"}`,
		"empty transcript":     `{"session_id": "abcdef-1234", "transcript_path": ""}`,
		"numeric transcript":   `{"session_id": "abcdef-1234", "transcript_path": 5}`,
		"numeric session_id":   `{"session_id": 5, "transcript_path": "C:\\x.jsonl"}`,
		"dict transcript_path": `{"session_id": "abcdef-1234", "transcript_path": {"a": 1}}`,
	} {
		c := ssQCtx(t, b, payload)
		if why := ssQTry(func() { ssQualityForce(c) }); why == "" {
			t.Errorf("%s: want a hand-off", name)
		}
	}
}

func TestSsQualityForceLeaseBusy(t *testing.T) {
	b := newSSQBox(t)
	sid := "33333333-aaaa-bbbb-cccc-dddddddddddd"
	tp, cache := b.shortSession(t, sid, time.Hour, time.Hour)
	holder := newPtLease(strings.TrimSuffix(cache, ".json")+".qlease", 0, true)
	if !holder.acquire() {
		t.Fatal("could not hold the lease")
	}
	defer holder.release()
	t.Setenv("TOKEN_OPTIMIZER_QUALITY_LOCK_TIMEOUT", "0")
	t.Setenv("TOKEN_OPTIMIZER_QUALITY_BOOTSTRAP_LOCK_TIMEOUT", "0")

	before, _ := os.ReadFile(cache)
	c := ssQCtx(t, b, ssQPayload(sid, tp))
	if why := ssQTry(func() { ssQualityForce(c) }); why != "" {
		t.Fatalf("handed off: %s", why)
	}
	after, _ := os.ReadFile(cache)
	if string(after) != string(before) || ptQExists(ssQMarker(b, sid)) {
		t.Error("a busy lease must leave the cache and the once-marker alone")
	}
	if !strings.Contains(c.err.String(), "lease busy, served stale score for session ...dddddddd") {
		t.Errorf("refresh breadcrumb: %q", c.err.String())
	}

	// Bootstrap variant.
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	c = ssQCtx(t, b, ssQPayload(sid, tp))
	if why := ssQTry(func() { ssQualityForce(c) }); why != "" {
		t.Fatalf("bootstrap handed off: %s", why)
	}
	if ptQExists(cache) || ptQExists(ssQMarker(b, sid)) {
		t.Error("a busy bootstrap lease must write nothing")
	}
	if !strings.Contains(c.err.String(), "lease busy, bootstrap skipped (no cache written) for session ...dddddddd") {
		t.Errorf("bootstrap breadcrumb: %q", c.err.String())
	}
}

func TestSsQualityForceFollowthrough(t *testing.T) {
	b := newSSQBox(t)
	sid := "44444444-aaaa-bbbb-cccc-dddddddddddd"
	tp, cache := b.shortSession(t, sid, time.Hour, time.Hour)
	old := strconv.FormatInt(time.Now().Add(-2*time.Hour).Unix(), 10)
	if err := os.WriteFile(cache, []byte(`{"score": 90, "_nudge_fill_pct_at_fire": 80, "_nudge_fire_epoch": `+old+`}`), 0o666); err != nil {
		t.Fatal(err)
	}
	c := ssQCtx(t, b, ssQPayload(sid, tp))
	if why := ssQTry(func() { ssQualityForce(c) }); why != "" {
		t.Fatalf("handed off: %s", why)
	}
	data, _ := os.ReadFile(cache)
	if strings.Contains(string(data), "_nudge_fill_pct_at_fire") || strings.Contains(string(data), "_nudge_fire_epoch") {
		t.Errorf("the fire-state was not consumed: %s", data)
	}
	if !ptQExists(ssQMarker(b, sid)) {
		t.Error("once-marker missing")
	}

	// A fire inside the window with a real fill drop would credit a
	// compression event: without a migrated trends.db that hands off, and
	// nothing is written first.
	recent := strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)
	seed := `{"score": 90, "_nudge_fill_pct_at_fire": 80, "_nudge_fire_epoch": ` + recent + `}`
	if err := os.WriteFile(cache, []byte(seed), 0o666); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(ssQMarker(b, sid))
	c = ssQCtx(t, b, ssQPayload(sid, tp))
	if why := ssQTry(func() { ssQualityForce(c) }); why == "" {
		t.Fatal("a credit without a migrated trends.db must hand off")
	}
	data, _ = os.ReadFile(cache)
	if string(data) != seed || ptQExists(ssQMarker(b, sid)) {
		t.Errorf("the hand-off came after a write: %s", data)
	}

	// A non-number fire-state raises inside the swallowed try: no effect.
	seed = `{"score": 90, "_nudge_fill_pct_at_fire": "80"}`
	if err := os.WriteFile(cache, []byte(seed), 0o666); err != nil {
		t.Fatal(err)
	}
	c = ssQCtx(t, b, ssQPayload(sid, tp))
	if why := ssQTry(func() { ssQualityForce(c) }); why != "" {
		t.Fatalf("handed off: %s", why)
	}
	data, _ = os.ReadFile(cache)
	if !strings.Contains(string(data), `"_nudge_fill_pct_at_fire": "80"`) {
		t.Errorf("a str fire-state must be carried untouched: %s", data)
	}
}

func TestSsQNumStr(t *testing.T) {
	for _, tc := range []struct {
		v    any
		want string
	}{{int64(80), "80"}, {80.0, "80.0"}, {12.5, "12.5"}, {true, "True"}, {1e-05, "1e-05"}} {
		if got := ssQNumStr(tc.v); got != tc.want {
			t.Errorf("str(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}
