package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func ptQRetryLines() []string {
	lines := []string{`{"type":"user","timestamp":"2026-11-30T10:00:00.000Z","message":{"content":"run the build"}}`}
	for i := 1; i <= 3; i++ {
		lines = append(lines,
			fmt.Sprintf(`{"type":"assistant","timestamp":"2026-11-30T10:00:0%d.000Z","message":{"content":[{"type":"tool_use","id":"b%d","name":"Bash","input":{"command":"make %d"}}]}}`, i, i, i),
			fmt.Sprintf(`{"type":"user","timestamp":"2026-11-30T10:00:0%d.500Z","message":{"content":[{"type":"tool_result","tool_use_id":"b%d","content":"error: boom","is_error":true}]}}`, i, i))
	}
	return lines
}

func TestPtQualityMessagesQuietTick(t *testing.T) {
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_SNAPSHOT_DIR": t.TempDir()})
	tr := ptQWriteLines(t, ptQSimpleLines)
	ptQSeedCache(t, e, tr, `{"score": 90}`, 300*time.Second)
	plan, write, ok := e.planQualityCache(tr)
	if !ok || !write {
		t.Fatal("plan")
	}
	m, ok := ptQTry(func() ptQTickMessages { return e.planTickMessages(plan) })
	if !ok {
		t.Fatal("handed off")
	}
	if m.secondWrite || m.stdout != "" || len(m.events) != 0 {
		t.Errorf("a quiet tick printed/wrote: %+v", m)
	}
	score, _ := pyObjGet(m.result, "score")
	if prev, _ := pyObjGet(m.result, "_nudge_previous_score"); pyDumps(prev, true, false) != pyDumps(score, true, false) {
		t.Errorf("_nudge_previous_score %v, score %v", prev, score)
	}
}

func TestPtQualityMessagesRetryLoop(t *testing.T) {
	snap := t.TempDir()
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_SNAPSHOT_DIR": snap, "CLAUDE_MODEL": "claude-opus-5-5"})
	e.trendsDB = func() (string, bool) { return snap + `\trends.db`, true }
	ptQSeedTrends(t, e)
	tr := ptQWriteLines(t, ptQRetryLines())
	ptQSeedCache(t, e, tr, `{"score": 90}`, 300*time.Second)
	plan, _, ok := e.planQualityCache(tr)
	if !ok {
		t.Fatal("plan")
	}
	m, ok := ptQTry(func() ptQTickMessages { return e.planTickMessages(plan) })
	if !ok {
		t.Fatal("handed off")
	}
	want := `{"systemMessage": "[Token Optimizer] Retry loop: 3 similar short results. Same approach may keep failing."}` + "\n"
	if !m.secondWrite || m.stdout != want || len(m.events) != 1 {
		t.Fatalf("loop tick: second=%v stdout=%q events=%d", m.secondWrite, m.stdout, len(m.events))
	}
	if c, _ := pyObjGet(m.result, "_loop_warning_count"); c != int64(1) {
		t.Errorf("_loop_warning_count %v", c)
	}
	if d, _ := m.events[0].detail.(string); !strings.HasPrefix(d, "type=retry_churn confidence=0.75 count=3 observed_chars=") {
		t.Errorf("detail %q", d)
	}
	// Already warned twice: no third warning.
	plan.result = pyObjSet(plan.result, "_loop_warning_count", int64(2))
	if m, _ := ptQTry(func() ptQTickMessages { return e.planTickMessages(plan) }); m.stdout != "" {
		t.Errorf("loop cap: %q", m.stdout)
	}
}

func TestPtQualityMessagesHandOffs(t *testing.T) {
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_SNAPSHOT_DIR": t.TempDir()})
	tr := ptQWriteLines(t, ptQSimpleLines)
	ptQSeedCache(t, e, tr, `{"score": 90}`, 300*time.Second)
	plan, _, _ := e.planQualityCache(tr)
	big := *plan
	big.qd = &ptQualityData{}
	*big.qd = *plan.qd
	n := pyI(400_000)
	w := int64(1_000_000)
	big.qd.ContextTokens, big.qd.ModelContextWindow = &n, &w
	if _, ok := ptQTry(func() ptQTickMessages { return e.planTickMessages(&big) }); ok {
		t.Error(">= 300K live tokens must hand off (size-based nudges, advisory shadow)")
	}
	// A score under 80 takes a quality checkpoint; this transcript is outside
	// the session-log root (a forged hook input), so compact_capture returns
	// None and the tick ends there without handing off.
	low := *plan
	low.result = pyObjSet(append(pyObj(nil), plan.result...), "score", 75.0)
	e.skipRedactGuard = true
	m, ok := ptQTry(func() ptQTickMessages { return e.planTickMessages(&low) })
	if !ok || m.checkpoints == nil {
		t.Error("a quality checkpoint from a transcript outside projects must plan cleanly")
	}
}
