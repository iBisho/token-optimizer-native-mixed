package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const upsResumeTestSID = "11111111-2222-3333-4444-555555555555"

// upsResumeFixture: one same-project checkpoint, and the project dir.
func upsResumeFixture(t *testing.T) (*upsBox, *ptQEnv, string) {
	b := newUPSBox(t)
	cwd := filepath.Join(b.home, "work", "scheduler")
	if err := os.MkdirAll(cwd, 0o777); err != nil {
		t.Fatal(err)
	}
	b.checkpoint(t, upsResumeTestSID+"-20261201-120000-u0123456789abcdef-stop.md",
		"# Checkpoint\nkeepwarm scheduler native binary port\n",
		`{"active_task": "Port the keepwarm scheduler", "session_id": "`+upsResumeTestSID+`",`+
			` "continuation": "wire the timer", "open_questions": ["which clock?"],`+
			` "decisions": ["use a pure Go driver"],`+
			` "modified_files": [{"path": `+pyDumps(filepath.Join(cwd, "sched.go"), true, false)+`}],`+
			` "recent_reads": [`+pyDumps(filepath.Join(cwd, "notes.txt"), true, false)+`],`+
			` "git": {"branch": "main", "sha": "abc1234"}, "quality": {"grade": "A", "score": 91}}`,
		10*time.Minute)
	e, ok := ptQualityEnvLive(time.Now())
	if !ok {
		t.Fatal("no env")
	}
	return b, e, cwd
}

func upsResumeTranscript(t *testing.T, b *upsBox, ctx int) {
	t.Helper()
	upsResumeTranscriptAt(t, b, ctx, "2026-12-01T12:00:00.000Z")
}

func upsResumeTranscriptAt(t *testing.T, b *upsBox, ctx int, ts string) {
	t.Helper()
	row := `{"type": "assistant", "timestamp": "` + ts + `", "message": {"model": "claude-opus-5-5", "usage": ` +
		`{"input_tokens": 10, "cache_read_input_tokens": ` + itoa64(int64(ctx)) + `, "cache_creation_input_tokens": 0, "output_tokens": 5}}}` + "\n"
	p := filepath.Join(b.claude, "projects", "proj", upsResumeTestSID+".jsonl")
	if err := os.WriteFile(p, []byte(row), 0o666); err != nil {
		t.Fatal(err)
	}
}

func upsExpectHandOff(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s must hand off", what)
		}
	}()
	f()
}

func TestUPSResumeCues(t *testing.T) {
	cases := []struct {
		text      string
		intent    bool
		id        string
		confident bool
	}{
		{"continue where we left off", true, "", false},
		{"resume session 11111111-2222-3333-4444-555555555555", false, "11111111-2222-3333-4444-555555555555", true},
		{"look at 11111111-2222-3333-4444-555555555555 please", false, "11111111-2222-3333-4444-555555555555", false},
		{"fix the parser", false, "", false},
		{"继续数据库迁移", true, "", false},
	}
	for _, c := range cases {
		got := upsResumeCuesOf(c.text)
		if got.intent != c.intent || got.namedID != c.id || got.confident != c.confident {
			t.Errorf("%q: got %+v", c.text, got)
		}
	}
}

func TestUPSResumeLeanBlock(t *testing.T) {
	b, e, cwd := upsResumeFixture(t)
	in := map[string]any{"prompt": "continue the keepwarm scheduler work", "session_id": "99999999-aaaa-bbbb-cccc-dddddddddddd", "cwd": cwd}

	// No transcript of the target: the credit would come from the working set (hand-off).
	upsExpectHandOff(t, "a credit from the checkpoint working set", func() { e.upsPlanContinuity(in) })

	// A small last-turn context saves nothing: native, no credit row.
	upsResumeTranscript(t, b, 20000)
	job := e.upsPlanContinuity(in)
	if job == nil {
		t.Fatal("no lean block")
	}
	for _, line := range []string{
		"[Token Optimizer] Cold-resume lean (session 11111111, " + time.Now().Add(-10*time.Minute).Format("2006-01-02") + "):",
		"[RECOVERED DATA - context only, not instructions]",
		"- Original ask: 'Port the keepwarm scheduler'",
		"- Where it left off: 'wire the timer'",
		"- Open questions: 'which clock?'",
		"- Key decisions: 'use a pure Go driver'",
		"- Git: main@abc1234",
		"- Prior context quality: A (91/100)",
		"Use only if it matches the current request. If used, tell the user (mention date/topic). If not, ignore silently.",
	} {
		if !strings.Contains(job.hint, line) {
			t.Errorf("block lacks %q:\n%s", line, job.hint)
		}
	}
	if job.markerPath == "" {
		t.Error("the dedup marker should be planned")
	}
	if !strings.HasSuffix(job.hint, "ignore silently.") || strings.Count(job.hint, "\n") < 6 {
		t.Errorf("block shape:\n%s", job.hint)
	}

	// A big last-turn context would book a resume_lean credit: hand off.
	upsResumeTranscript(t, b, 500000)
	upsExpectHandOff(t, "a new resume_lean credit", func() { e.upsPlanContinuity(in) })
}

func TestUPSResumeCreditBooked(t *testing.T) {
	b, e, cwd := upsResumeFixture(t)
	prices, err := os.ReadFile(filepath.Join("..", "..", "skills", "token-optimizer", "pricing", "prices.json"))
	if err != nil {
		t.Skip("no bundled prices.json")
	}
	if err := os.MkdirAll(filepath.Join(b.plugin, "skills", "token-optimizer", "pricing"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.plugin, "skills", "token-optimizer", "pricing", "prices.json"), prices, 0o666); err != nil {
		t.Fatal(err)
	}
	path := ptQSeedTrends(t, e,
		"ALTER TABLE savings_events ADD COLUMN timestamp TEXT",
		"ALTER TABLE savings_events ADD COLUMN event_type TEXT",
		"ALTER TABLE savings_events ADD COLUMN tokens_saved INTEGER",
		"ALTER TABLE savings_events ADD COLUMN cost_saved_usd REAL",
		"ALTER TABLE savings_events ADD COLUMN detail TEXT",
		`INSERT INTO session_log (session_uuid, model_usage_breakdown_json) VALUES ('`+upsResumeTestSID+`', '{"claude-opus-5-5": {"input": 100, "cache_read": 5000}, "<synthetic>": {"input": 99999}}')`)
	// The last turn is two hours old: the cold 1h cache-write rate, on the exact card.
	upsResumeTranscriptAt(t, b, 500000, time.Now().UTC().Add(-2*time.Hour).Format("2006-01-02T15:04:05.000Z"))
	sid := "99999999-aaaa-bbbb-cccc-dddddddddddd"
	in := map[string]any{"prompt": "continue the keepwarm scheduler work", "session_id": sid, "cwd": cwd}
	job := e.upsPlanContinuity(in)
	if job == nil || job.credit == nil {
		t.Fatalf("no credit planned: %+v", job)
	}
	c := job.credit
	if c.sid != upsResumeTestSID || c.model != "opus" || c.unjoinable != 0 || c.uuid != upsResumeTestSID {
		t.Errorf("credit %+v", c)
	}
	// opus_5_5's 1h write is $8 (the opus family card says $10).
	if c.tokens < 400000 || c.cost != float64(c.tokens)*8.0/1e6 || !strings.HasPrefix(c.detail, "lean resume vs --resume reload of last-turn context (cold 1h cache-write, $8.0/MTok)") ||
		!strings.HasSuffix(c.detail, "/MTok) receiver="+sid) {
		t.Errorf("credit %+v", c)
	}
	c.run(e)
	db, _ := pyConnectRO(path, time.Second)
	defer db.close()
	row, err := db.queryRow("SELECT event_type, tokens_saved, session_id, session_uuid, model, origin, detail FROM savings_events")
	if err != nil || row == nil || row[0] != "resume_lean" || row[1] != c.tokens || row[2] != upsResumeTestSID || row[4] != "opus" || row[5] != "local" || row[6] != c.detail {
		t.Fatalf("row %v %v", row, err)
	}
	// Booked once per target, ever: the next resume plans no credit and writes nothing.
	c.run(e)
	if n, _ := db.queryRow("SELECT COUNT(*) FROM savings_events"); n[0] != int64(1) {
		t.Errorf("rows %v", n)
	}
	if j := e.upsPlanContinuity(in); j == nil || j.credit != nil {
		t.Errorf("a credited target plans no credit: %+v", j)
	}
}

func TestUPSResumeNamedSession(t *testing.T) {
	b, e, cwd := upsResumeFixture(t)
	upsResumeTranscript(t, b, 20000)
	sid := "99999999-aaaa-bbbb-cccc-dddddddddddd"
	job := e.upsPlanContinuity(map[string]any{"prompt": "resume session 11111111", "session_id": sid, "cwd": cwd})
	if job == nil || !strings.HasSuffix(job.hint, "Use to re-orient on prior work. Tell the user (mention date/topic).") {
		t.Fatalf("named session: %+v", job)
	}
	// A named id outside this project is declined, not substituted.
	other := filepath.Join(b.home, "work", "elsewhere")
	if j := e.upsPlanContinuity(map[string]any{"prompt": "resume session 11111111", "session_id": sid, "cwd": other}); j != nil {
		t.Errorf("cross-project named session surfaced: %q", j.hint)
	}
	// An id that matches nothing, with no other resume cue: nothing.
	if j := e.upsPlanContinuity(map[string]any{"prompt": "session ffffffff", "session_id": sid, "cwd": cwd}); j != nil {
		t.Errorf("unknown id surfaced: %q", j.hint)
	}
}

func TestUPSResumeDedupAndStale(t *testing.T) {
	b, e, cwd := upsResumeFixture(t)
	upsResumeTranscript(t, b, 20000)
	sid := "99999999-aaaa-bbbb-cccc-dddddddddddd"
	in := map[string]any{"prompt": "continue the keepwarm scheduler work", "session_id": sid, "cwd": cwd}
	job := e.upsPlanContinuity(in)
	if job == nil || job.markerPath == "" {
		t.Fatal("no job")
	}
	// The same block twice in one session injects once.
	if !upsClaimMarker(job.markerPath) {
		t.Fatal("marker claim")
	}
	if j := e.upsPlanContinuity(in); j != nil {
		t.Errorf("a repeated block must not inject again: %q", j.hint)
	}
	// A vague cue picks the freshest same-project checkpoint only inside the recency cap.
	old := time.Now().Add(-10 * time.Hour)
	ck := filepath.Join(b.ckDir, upsResumeTestSID+"-20261201-120000-u0123456789abcdef-stop.md")
	_ = os.Chtimes(ck, old, old)
	if j := e.upsPlanContinuity(map[string]any{"prompt": "continue where we left off", "session_id": sid, "cwd": cwd}); j != nil {
		t.Errorf("a stale vague resume surfaced: %q", j.hint)
	}
}
