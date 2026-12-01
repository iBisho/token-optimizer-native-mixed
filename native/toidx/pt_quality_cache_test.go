package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func ptQSeedCache(t *testing.T, e *ptQEnv, transcript, content string, age time.Duration) string {
	t.Helper()
	p := e.cachePathFor(transcript)
	ptQWrite(t, p, content)
	old := e.now.Add(-age)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPtQualityCachePlanGates(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	tr := ptQWriteLines(t, ptQSimpleLines)
	if _, write, ok := e.planQualityCache(tr); !ok || write {
		t.Errorf("no cache yet: write=%v ok=%v (a throttle-only tick never bootstraps)", write, ok)
	}
	ptQSeedCache(t, e, tr, `{"score": 90}`, 10*time.Second)
	if _, write, ok := e.planQualityCache(tr); !ok || write {
		t.Errorf("fresh cache: write=%v ok=%v", write, ok)
	}
	if _, write, ok := e.planQualityCache(filepath.Join(t.TempDir(), "gone.jsonl")); !ok || write {
		t.Errorf("missing transcript: write=%v ok=%v", write, ok)
	}
	if _, _, ok := e.planQualityCache(nil); ok {
		t.Error("no transcript_path must hand off (Python searches the jsonl by session id)")
	}
}

func TestPtQualityCachePlanAndWrite(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	tr := ptQWriteLines(t, ptQSimpleLines)
	cache := ptQSeedCache(t, e, tr, `{"score": 80, "score_version": 3, "_nudge_count": 2, "_nudge_previous_score": 70, "_compact_bumped_at": 5}`, 300*time.Second)
	plan, write, ok := e.planQualityCache(tr)
	if !ok || !write {
		t.Fatalf("plan: write=%v ok=%v", write, ok)
	}
	var keys []string
	for _, kv := range plan.result {
		keys = append(keys, kv.k)
	}
	tail := strings.Join(keys[len(keys)-23:], ",")
	want := "_quality_checkpoint,parse_reason,last_measured_score,_nudge_count,_nudge_previous_score,total_messages," +
		"decisions_found,_compact_bumped_at,turns,timestamp,session_file,model,topic,degradation_band,fill_pct," +
		"model_context_window,model_context_window_source,context_window_contradicted,_status_telemetry," +
		"session_start_ts,active_agents,cache_hit_rate"
	if !strings.HasSuffix(tail, want) {
		t.Errorf("result keys end:\n got %s\nwant ...%s", tail, want)
	}
	for k, v := range map[string]string{
		"total_messages": "1", "decisions_found": "0", "turns": "0", "session_file": `"s.jsonl"`,
		"model": `"claude-opus-5-5"`, "topic": "null", "cache_hit_rate": "0.943", "_nudge_count": "2",
		"_compact_bumped_at": "5", "parse_reason": "null", "timestamp": `"2027-01-15T08:00:00+00:00"`,
		"active_agents": "[]", "session_start_ts": strconv.FormatInt(time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC).Unix(), 10),
	} {
		got, _ := pyObjGet(plan.result, k)
		if s := pyDumps(got, true, false); s != v {
			t.Errorf("%s = %s, want %s", k, s, v)
		}
	}
	score, _ := pyObjGet(plan.result, "score")
	if lms, _ := pyObjGet(plan.result, "last_measured_score"); pyDumps(lms, true, false) != pyDumps(score, true, false) {
		t.Errorf("last_measured_score %v, score %v", lms, score)
	}
	if plan.markerPath != filepath.Join(e.cacheDir, ".quality-cache-throttle-s") || plan.leasePath != strings.TrimSuffix(cache, ".json")+".qlease" {
		t.Errorf("paths %s %s", plan.markerPath, plan.leasePath)
	}

	var stderr string
	l := plan.lock(e, nil, func(s string) { stderr += s })
	if l == nil {
		t.Fatalf("lock busy: %q", stderr)
	}
	if !ptQWriteQualityCache(e.cacheDir, plan.cachePath, plan.markerPath, plan.result) {
		t.Fatal("write")
	}
	l.release()
	data, _ := os.ReadFile(cache)
	if string(data) != pyDumps(plan.result, true, false) {
		t.Error("cache file is not json.dump(result)")
	}
	if st, err := os.Stat(plan.markerPath); err != nil || time.Since(st.ModTime()) > time.Minute {
		t.Errorf("throttle marker not touched: %v", err)
	}
	lease, _ := os.ReadFile(plan.leasePath)
	if !strings.Contains(string(lease), `"released":1`) {
		t.Errorf("lease tombstone %s", lease)
	}
	// A second tick now finds a fresh cache.
	e.now = time.Now()
	if _, write, ok := e.planQualityCache(tr); !ok || write {
		t.Errorf("after the write: write=%v ok=%v", write, ok)
	}
}

func TestPtQualityCacheLeaseBusy(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	tr := ptQWriteLines(t, ptQSimpleLines)
	ptQSeedCache(t, e, tr, `{"score": 80}`, 300*time.Second)
	plan, _, ok := e.planQualityCache(tr)
	if !ok {
		t.Fatal("plan")
	}
	held := newPtLease(plan.leasePath, 0, true)
	if !held.acquire() {
		t.Fatal("first lease")
	}
	defer held.release()
	var stderr string
	if l := plan.lock(e, func() float64 { return 0.05 }, func(s string) { stderr += s }); l != nil {
		t.Fatal("lease must be busy")
	}
	if stderr != "[Token Optimizer] quality-cache: lease busy, served stale score for session ...-cache-s\n" {
		t.Errorf("breadcrumb %q", stderr)
	}
}

func TestPtQualityUTCISO(t *testing.T) {
	if got := ptQUTCISO(time.Date(2026, 12, 1, 3, 4, 5, 120000000, time.UTC)); got != "2026-12-01T03:04:05.120000+00:00" {
		t.Error(got)
	}
	if got := ptQUTCISO(time.Date(2026, 12, 1, 3, 4, 5, 999, time.UTC)); got != "2026-12-01T03:04:05+00:00" {
		t.Error(got)
	}
}
