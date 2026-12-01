package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ptQSizeFixture is a measured session whose transcript reports 400K live
// tokens in a 1M window, with a migrated trends.db.
func ptQSizeFixture(t *testing.T) (*ptQEnv, *ptQCachePlan) {
	t.Helper()
	snap := t.TempDir()
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_SNAPSHOT_DIR": snap, "CLAUDE_MODEL": "claude-opus-5-5"})
	e.skipRedactGuard = true
	e.trendsDB = func() (string, bool) { return snap + `\trends.db`, true }
	ptQSeedTrends(t, e)
	tr := filepath.Join(t.TempDir(), "eq-size-sess.jsonl")
	ptQWrite(t, tr, strings.Join(ptQSimpleLines, "\n")+"\n")
	ptQSeedCache(t, e, tr, `{"score": 90}`, 300*time.Second)
	plan, _, ok := e.planQualityCache(tr)
	if !ok {
		t.Fatal("plan")
	}
	q := *plan.qd
	n := pyI(400_000)
	w := int64(1_000_000)
	q.ContextTokens, q.ModelContextWindow = &n, &w
	p := *plan
	p.qd = &q
	return e, &p
}

func TestPtQualitySizeShadowAndNoAdvisory(t *testing.T) {
	e, p := ptQSizeFixture(t)
	m, ok := ptQTry(func() ptQTickMessages { return e.planTickMessages(p) })
	if !ok {
		t.Fatal("handed off")
	}
	if m.secondWrite || m.stdout != "" {
		t.Errorf("blocked advisory printed: %+v", m)
	}
	// The hourly shadow record: a marker write and one event.
	if len(m.markers) != 1 || m.markers[0].bucket != e.now.Unix()/3600 || !strings.Contains(m.markers[0].path, "once-context-advisory-shadow-") {
		t.Errorf("markers: %+v", m.markers)
	}
	if len(m.events) != 1 {
		t.Fatalf("events: %d", len(m.events))
	}
	d, _ := m.events[0].detail.(string)
	for _, want := range []string{`"source": "transcript"`, `"tokens": 400000`, `"window": 1000000`, `"no_checkpoint": true`,
		`"300000": {"below": false, "eligible": false}`, `"400000": {"below": false, "eligible": false}`} {
		if !strings.Contains(d, want) {
			t.Errorf("shadow detail lacks %s: %s", want, d)
		}
	}
	if m.events[0].feature != "context_advisory_shadow" || m.events[0].tier != "estimated" {
		t.Errorf("event: %+v", m.events[0])
	}
	// The marker for this hour exists: no second record.
	m.markers[0].run()
	m2 := e.planTickMessages(p)
	if len(m2.markers) != 0 || len(m2.events) != 0 {
		t.Errorf("shadow repeated within the hour: %+v", m2)
	}
}

func TestPtQualitySizeAdvisoryFires(t *testing.T) {
	e, p := ptQSizeFixture(t)
	p.qd.ToolCalls, p.qd.SafePause = 10, true
	dir := e.checkpointDir()
	ptQWrite(t, filepath.Join(dir, ptQSanitizeSession(p.sessionID)+"-20270115-000000-uabcdef0123456789-progressive-20.md"),
		"# Session State Checkpoint\nGenerated: x\n\n## Active Task\nport the tick please, this is long enough\n")
	cp := filepath.Join(dir, ptQSanitizeSession(p.sessionID)+"-20270115-000000-uabcdef0123456789-progressive-20.md")
	at := e.now.Add(-60 * time.Second)
	_ = os.Chtimes(cp, at, at)
	m, ok := ptQTry(func() ptQTickMessages { return e.planTickMessages(p) })
	if !ok {
		t.Fatal("handed off")
	}
	want := `{"systemMessage": "[Token Optimizer] 400K tokens in use. Checkpoint saved recently; consider compacting at the end of this step."}` + "\n"
	if !m.secondWrite || m.stdout != want {
		t.Fatalf("advisory: second=%v stdout=%q", m.secondWrite, m.stdout)
	}
	if got, _ := pyObjGet(m.result, "_context_advisory_fired"); got != true {
		t.Errorf("_context_advisory_fired %v", got)
	}
	if len(m.events) != 2 || m.events[1].feature != "context_size_advisory" {
		t.Fatalf("events: %+v", m.events)
	}
	if d, _ := m.events[1].detail.(string); d != "tokens=400000 threshold=350000 window=1000000 source=transcript" {
		t.Errorf("detail %q", d)
	}
	if len(m.nudges) != 1 || m.nudges[0].kind != "context_size" || m.nudges[0].tokens != int64(400000) {
		t.Errorf("nudges: %+v", m.nudges)
	}
	// Two markers: the shadow bucket and the once-per-session advisory claim.
	if len(m.markers) != 2 || m.markers[1].bucket != -1 {
		t.Errorf("markers: %+v", m.markers)
	}
	for _, mk := range m.markers {
		mk.run()
	}
	e.recordNudges(p.sessionID, m.nudges)
	path, _ := e.trendsDB()
	db, ok2 := pyConnectRO(path, time.Second)
	if !ok2 {
		t.Fatal("trends")
	}
	row, err := db.queryRow("SELECT kind, context_tokens, status FROM nudge_events")
	db.close()
	if err != nil || row == nil || row[0] != "context_size" || row[1] != int64(400000) || row[2] != "pending" {
		t.Errorf("nudge row: %v %v", row, err)
	}
	// Claimed: the next tick is silent.
	if m3 := e.planTickMessages(p); m3.stdout != "" {
		t.Errorf("a second advisory: %q", m3.stdout)
	}
}

func TestPtQualitySizeCompactNudge(t *testing.T) {
	e, p := ptQSizeFixture(t)
	p.result = pyObjSet(append(pyObj(nil), p.result...), "score", 60.0)
	p.result = pyObjSet(p.result, "_nudge_previous_score", 90.0)
	m, ok := ptQTry(func() ptQTickMessages { return e.planTickMessages(p) })
	if !ok {
		t.Fatal("handed off")
	}
	if want := `{"systemMessage": "[Token Optimizer] Quality 60.0 (was 90.0). /compact."}` + "\n"; m.stdout != want {
		t.Fatalf("stdout %q", m.stdout)
	}
	for k, want := range map[string]string{"_nudge_count": "1", "_nudge_previous_score": "60.0"} {
		if got, _ := pyObjGet(m.result, k); pyDumps(got, true, false) != want {
			t.Errorf("%s = %v", k, got)
		}
	}
	if len(m.events) == 0 || m.events[0].feature != "quality_nudge" {
		t.Fatalf("events: %+v", m.events)
	}
	if d, _ := m.events[0].detail.(string); !strings.HasPrefix(d, "score=60.0 prev=90.0 drop=30.0 fill_pct=") {
		t.Errorf("detail %q", d)
	}
	if len(m.nudges) != 1 || m.nudges[0].kind != "compact_tip" {
		t.Errorf("nudges: %+v", m.nudges)
	}
}

// ptQFreshFixture is ptQSizeFixture degraded enough for the fresh-session
// nudge (quality 50 at 60% of a 1M window), with a plugin root that holds the
// repository's bundled prices.json and a session store whose repeatedly-read
// files add up to 25000 tokens.
func ptQFreshFixture(t *testing.T) (*ptQEnv, *ptQCachePlan) {
	t.Helper()
	e, p := ptQSizeFixture(t)
	p.result = pyObjSet(append(pyObj(nil), p.result...), "score", 50.0)
	p.result = pyObjSet(p.result, "_nudge_previous_score", 55.0)
	p.result = pyObjSet(p.result, "fill_pct", 60.0)
	p.result = pyObjSet(p.result, "model_context_window", int64(1_000_000))
	root := t.TempDir()
	prices, err := os.ReadFile(filepath.Join("..", "..", "skills", "token-optimizer", "pricing", "prices.json"))
	if err != nil {
		t.Fatal(err)
	}
	ptQWrite(t, filepath.Join(root, "skills", "token-optimizer", "pricing", "prices.json"), string(prices))
	old := ptPluginRoot
	ptPluginRoot = root
	t.Cleanup(func() { ptPluginRoot = old })
	trends, _ := e.trendsDB()
	store := filepath.Join(filepath.Dir(trends), "session-store", p.sessionID+".db")
	if err := os.MkdirAll(filepath.Dir(store), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := pyConnect(store, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	if err := db.script("CREATE TABLE file_reads (file_path TEXT, tokens_est INTEGER, read_count INTEGER, last_access REAL);\n" +
		"INSERT INTO file_reads VALUES ('a', 20000, 3, 5), ('b', 5000, 2, 4), ('c', 90000, 1, 6);\n"); err != nil {
		t.Fatal(err)
	}
	return e, p
}

func TestPtQualitySizeFreshNudgeFires(t *testing.T) {
	e, p := ptQFreshFixture(t)
	m, ok := ptQTry(func() ptQTickMessages { return e.planTickMessages(p) })
	if !ok {
		t.Fatal("handed off")
	}
	// 60% of 1M, less the 1000-token lean block: ~599K. Opus is $0.50/MTok on
	// cache reads, so (599000-25000) tokens save $0.287 a turn; the one-time cost
	// (1000 cache-write + 25000 input tokens) is $0.13125, repaid in 1 turn.
	want := `{"systemMessage": "[Token Optimizer] 60% full, quality 50.0. Fresh session reclaims ~599K ` +
		`(saves ~$0.29 per turn, pays back after ~1 turn, est.). Say \"continue this\"."}` + "\n"
	if !m.secondWrite || m.stdout != want {
		t.Fatalf("second=%v stdout=%q", m.secondWrite, m.stdout)
	}
	if got, _ := pyObjGet(m.result, "_fresh_nudge_fired"); got != true {
		t.Errorf("_fresh_nudge_fired %v", got)
	}
	// It takes precedence over the /compact nudge: the baseline is left alone.
	if got, _ := pyObjGet(m.result, "_nudge_previous_score"); got != 55.0 {
		t.Errorf("_nudge_previous_score %v", got)
	}
	var fresh *ptQPlannedEvent
	for _, ev := range m.events {
		if ev.feature == "fresh_session_nudge" {
			fresh = ev
		}
	}
	if fresh == nil {
		t.Fatalf("no fresh_session_nudge event: %+v", m.events)
	}
	if d, _ := fresh.detail.(string); d != "score=50.0 fill_pct=60.0 est_saved=599000" {
		t.Errorf("detail %q", d)
	}
	if len(m.nudges) != 1 || m.nudges[0].kind != "fresh_session" || m.nudges[0].tokens != int64(400000) {
		t.Errorf("nudges: %+v", m.nudges)
	}
	claimed := false
	for _, mk := range m.markers {
		claimed = claimed || (mk.bucket == -1 && strings.Contains(mk.path, "once-fresh-nudge-"))
	}
	if !claimed {
		t.Errorf("no fresh-nudge claim among %+v", m.markers)
	}
}

func TestPtQualitySizeFreshNudgeHandsOffWithoutRates(t *testing.T) {
	for name, mutate := range map[string]func(e *ptQEnv, p *ptQCachePlan){
		"no prices.json": func(e *ptQEnv, p *ptQCachePlan) { ptPluginRoot = t.TempDir() },
		"pinned as-of date": func(e *ptQEnv, p *ptQCachePlan) {
			orig := e.lookup
			e.lookup = func(k string) (string, bool) {
				if k == "TOKEN_OPTIMIZER_PRICING_AS_OF" {
					return "2026-01-01", true
				}
				return orig(k)
			}
		},
		"no session store": func(e *ptQEnv, p *ptQCachePlan) {
			trends, _ := e.trendsDB()
			_ = os.Remove(filepath.Join(filepath.Dir(trends), "session-store", p.sessionID+".db"))
		},
	} {
		e, p := ptQFreshFixture(t)
		mutate(e, p)
		if _, ok := ptQTry(func() ptQTickMessages { return e.planTickMessages(p) }); ok {
			t.Errorf("%s: a nudge Go cannot price must hand off", name)
		}
	}
}

func TestPtQualitySizeFreshNudgeSpentMarker(t *testing.T) {
	e, p := ptQSizeFixture(t)
	p.result = pyObjSet(append(pyObj(nil), p.result...), "score", 50.0)
	p.result = pyObjSet(p.result, "_nudge_previous_score", 55.0)
	p.result = pyObjSet(p.result, "fill_pct", 60.0)
	// Once its marker exists the nudge is spent: no pricing, no hand-off.
	mp, _ := e.onceMarker("fresh-nudge", p.sessionID)
	ptQWrite(t, mp, `{"ts": 1}`)
	m, ok := ptQTry(func() ptQTickMessages { return e.planTickMessages(p) })
	if !ok {
		t.Fatal("handed off with the marker present")
	}
	if got, _ := pyObjGet(m.result, "_fresh_nudge_fired"); got != true {
		t.Errorf("_fresh_nudge_fired %v", got)
	}
}

func ptQSanitizeSession(s string) string { return ptSanitizeSessionID(s) }
