package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const pcPostSID = "99999999-aaaa-bbbb-cccc-dddddddddddd"

func pcPostPayload(tp string, extra string) []byte {
	return []byte(`{"hook_event_name": "PostCompact", "session_id": "` + pcPostSID + `", "transcript_path": ` +
		pyDumps(tp, true, false) + extra + `}`)
}

func pcReadCache(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A PostCompact refresh ignores the throttle, counts the compaction once and
// leaves the count alone on the next call inside the bump window.
func TestPcPostRefreshCountsCompaction(t *testing.T) {
	b := newUPSBox(t)
	tp, cache := b.shortSession(t, pcPostSID, 5*time.Second, time.Hour) // a young cache: force ignores it
	before, _ := os.Stat(cache)
	var out, errb bytes.Buffer
	run := func() {
		t.Helper()
		ptWhy = ""
		if !pcNativeTo("post", pcPostPayload(tp, ""), "", hookPlan{}, time.Now(), &out, &errb) {
			t.Fatalf("handed off: %s", ptHandOffReason("?"))
		}
	}
	run()
	after, _ := os.Stat(cache)
	if !after.ModTime().After(before.ModTime()) {
		t.Fatal("force must rewrite a young cache")
	}
	got := pcReadCache(t, cache)
	if !strings.Contains(got, `"compactions": 1`) || !strings.Contains(got, `"_compact_bumped_at": `) {
		t.Errorf("the compaction was not counted: %s", got)
	}
	if out.Len() != 0 {
		t.Errorf("a healthy short session prints nothing: %q", out.String())
	}
	// Again inside the 60 s window: the pending bump holds the count at 1.
	run()
	got = pcReadCache(t, cache)
	if !strings.Contains(got, `"compactions": 1`) {
		t.Errorf("a second PostCompact double-counted: %s", got)
	}
	// A transcript that already carries the boundary is not counted again.
	b.shortSession(t, pcPostSID, time.Hour, time.Hour)
	boundary := `{"type": "system", "subtype": "compact_boundary", "timestamp": "` +
		time.Now().UTC().Add(-20*time.Second).Format("2006-01-02T15:04:05.000Z") + `"}` + "\n"
	f, err := os.OpenFile(tp, os.O_WRONLY|os.O_APPEND, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(boundary)
	_ = f.Close()
	run()
	got = pcReadCache(t, cache)
	if !strings.Contains(got, `"compactions": 1`) || strings.Contains(got, `"_compact_bumped_at"`) {
		t.Errorf("a boundary already in the transcript was counted twice: %s", got)
	}
}

func TestPcPostBootstrap(t *testing.T) {
	b := newUPSBox(t)
	tp, cache := b.shortSession(t, pcPostSID, time.Hour, time.Hour)
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if !pcNativeTo("post", pcPostPayload(tp, ""), "", hookPlan{}, time.Now(), &out, &errb) {
		t.Fatalf("bootstrap handed off: %s", ptHandOffReason("?"))
	}
	if got := pcReadCache(t, cache); !strings.Contains(got, `"total_messages": 2`) || !strings.Contains(got, `"compactions": 1`) {
		t.Errorf("bootstrap cache: %s", got)
	}
	if _, err := os.Stat(filepath.Join(b.cacheDir, ".quality-cache-throttle-"+pcPostSID)); err != nil {
		t.Errorf("throttle marker missing: %v", err)
	}
}

// The nudge that preceded the compaction is consumed whether or not it earns a credit.
func TestPcPostConsumesNudgeState(t *testing.T) {
	b := newUPSBox(t)
	tp, cache := b.shortSession(t, pcPostSID, time.Hour, time.Hour)
	seed := `{"score": 90, "_nudge_fill_pct_at_fire": 0.5, "_nudge_fire_epoch": ` +
		pyFloatStr(float64(time.Now().Unix())-30) + `, "_nudge_count": 1}`
	if err := os.WriteFile(cache, []byte(seed), 0o666); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if !pcNativeTo("post", pcPostPayload(tp, ""), "", hookPlan{}, time.Now(), &out, &errb) {
		t.Fatalf("handed off: %s", ptHandOffReason("?"))
	}
	got := pcReadCache(t, cache)
	if strings.Contains(got, `"_nudge_fill_pct_at_fire"`) || strings.Contains(got, `"_nudge_fire_epoch"`) {
		t.Errorf("fire state not consumed: %s", got)
	}
	if !strings.Contains(got, `"_nudge_count": 1`) {
		t.Errorf("the nudge counter must survive: %s", got)
	}
}

// A credit needs trends.db: without a migrated one the call goes to Python.
func TestPcPostCreditNeedsTrends(t *testing.T) {
	b := newUPSBox(t)
	tp, cache := b.shortSession(t, pcPostSID, time.Hour, time.Hour)
	seed := `{"score": 90, "_nudge_fill_pct_at_fire": 60, "_nudge_fire_epoch": ` + pyFloatStr(float64(time.Now().Unix())-30) + `}`
	if err := os.WriteFile(cache, []byte(seed), 0o666); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	ptWhy = ""
	if pcNativeTo("post", pcPostPayload(tp, ""), "", hookPlan{}, time.Now(), &out, &errb) {
		t.Fatal("a credit without trends.db answered natively")
	}
	if got := pcReadCache(t, cache); got != seed {
		t.Errorf("a hand-off wrote the cache: %s", got)
	}
}

func TestPcPostHandOffs(t *testing.T) {
	b := newUPSBox(t)
	tp, _ := b.shortSession(t, pcPostSID, time.Hour, time.Hour)
	var out, errb bytes.Buffer
	for name, payload := range map[string]string{
		"session start":      `{"hook_event_name": "SessionStart", "transcript_path": ` + pyDumps(tp, true, false) + `}`,
		"no transcript":      `{"hook_event_name": "PostCompact", "session_id": "` + pcPostSID + `"}`,
		"transcript missing": `{"hook_event_name": "PostCompact", "transcript_path": ` + pyDumps(tp+".gone", true, false) + `}`,
		"numeric transcript": `{"hook_event_name": "PostCompact", "transcript_path": 5}`,
		"event of a list":    `{"hook_event_name": ["x"], "transcript_path": ` + pyDumps(tp, true, false) + `}`,
	} {
		ptWhy = ""
		if pcNativeTo("post", []byte(payload), "", hookPlan{}, time.Now(), &out, &errb) {
			t.Errorf("%s answered natively", name)
		}
		if ptWhy == "" {
			t.Errorf("%s: no reason noted", name)
		}
	}
}

func TestPcRecentCompactBoundary(t *testing.T) {
	b := newUPSBox(t)
	now := time.Now()
	e, ok := ptQualityEnvLive(now)
	if !ok {
		t.Fatal("env")
	}
	iso := func(age time.Duration) string { return now.UTC().Add(-age).Format("2006-01-02T15:04:05.000Z") }
	row := func(age time.Duration) string {
		return `{"type": "system", "subtype": "compact_boundary", "timestamp": "` + iso(age) + `"}` + "\n"
	}
	// A message that merely mentions the marker must not count as the boundary.
	noise := `{"type": "user", "message": {"content": "grep compact_boundary in the logs"}}` + "\n"
	broken := `{"type": "system", "subtype": "compact_boundary", "timestamp": ` + "\n" // marker, bad JSON
	cases := []struct {
		name, body string
		want       bool
	}{
		{"fresh", row(30 * time.Second), true},
		{"stale", row(10 * time.Minute), false},
		{"newest wins over an older fresh one", row(20*time.Second) + row(10*time.Minute), false},
		{"noise after a fresh one", row(20*time.Second) + noise, true},
		{"bad json after a fresh one", row(20*time.Second) + broken, true},
		{"no marker", `{"type": "user"}` + "\n", false},
		{"no timestamp", `{"type": "system", "subtype": "compact_boundary"}` + "\n", false},
		{"future row", row(-time.Hour), false},
	}
	for _, c := range cases {
		p := filepath.Join(b.home, "t.jsonl")
		if err := os.WriteFile(p, []byte(c.body), 0o666); err != nil {
			t.Fatal(err)
		}
		if got := e.recentCompactBoundary(p); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if e.recentCompactBoundary(filepath.Join(b.home, "missing.jsonl")) {
		t.Error("a missing file is not a boundary")
	}
}

// The PostCompact lease takes over a lease another process just released.
func TestPcLeaseReclaimReleased(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.qlease")
	// Released by a foreign pid a moment ago: the reuse window shields it from a plain taker.
	now := ptNow()
	meta := `{"created_wall":` + pyFloatStr(now-1) + `,"expires_wall":` + pyFloatStr(now+60) +
		`,"nonce":"abc","pid":1,"released":1,"reuse_wall":` + pyFloatStr(now+60) + `}`
	if err := os.WriteFile(path, []byte(meta), 0o666); err != nil {
		t.Fatal(err)
	}
	plain := newPtLease(path, 0, true)
	if plain.readOwner() == nil {
		t.Fatalf("the hand-built lease file did not parse: %s", meta)
	}
	if plain.reclaimIfExpired() {
		t.Fatal("a plain taker must wait out the reuse window")
	}
	post := newPtLease(path, 0, true)
	post.reclaimReleased = true
	if !post.reclaimIfExpired() {
		t.Error("reclaim_released must take the released lease")
	}
}
