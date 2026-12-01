package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ptQSeedTrends builds a trends.db in the shape _init_trends_db leaves.
func ptQSeedTrends(t *testing.T, e *ptQEnv, extra ...string) string {
	t.Helper()
	path, _ := e.trendsDB()
	db, err := pyConnect(path, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	if _, err := db.exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, tbl := range ptQTrendsTables {
		cols := append([]string{"id INTEGER PRIMARY KEY AUTOINCREMENT"}, ptQTrendsColumns[tbl]...)
		switch tbl {
		case "schema_migrations":
			cols = []string{"name TEXT PRIMARY KEY"}
		case "token_optimizer_meta":
			cols = []string{"key TEXT PRIMARY KEY", "value TEXT"}
		case "compression_events":
			cols = append(cols, "timestamp", "feature", "command_pattern", "original_tokens", "compressed_tokens",
				"compression_ratio", "quality_preserved", "verified", "detail")
		case "session_log":
			cols = append(cols, "quality_grade_x")
		}
		b.WriteString("CREATE TABLE " + tbl + " (" + strings.Join(cols, ", ") + ");\n")
	}
	for _, idx := range ptQTrendsIndexes {
		b.WriteString("CREATE INDEX " + idx + " ON daily_stats (session_count);\n")
	}
	b.WriteString("INSERT INTO schema_migrations VALUES ('unmeasured_quality_null_v1'), ('activity_dating_v1');\n")
	b.WriteString("INSERT INTO token_optimizer_meta VALUES ('sidechain_classifier_v2_done', 'x'), ('reported_token_backfill_done', 'x');\n")
	for _, s := range extra {
		b.WriteString(s + ";\n")
	}
	if err := db.script(b.String()); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPtQualityTrendsReadyAndLog(t *testing.T) {
	e := newPtQTestEnv(t, map[string]string{"CLAUDE_MODEL": "claude-opus-5-5"})
	if e.trendsReady() {
		t.Fatal("a missing trends.db must hand off (_init_trends_db creates it)")
	}
	path := ptQSeedTrends(t, e)
	if !e.trendsReady() {
		t.Fatal("a fully migrated trends.db must be ready")
	}
	p, ok := ptQTry(func() *ptQPlannedEvent {
		return e.planCompressionEvent(ptQCompressionEvent{feature: "loop_detection", originalText: strings.Repeat(" ", 2000),
			compressedText: "loop:retry_churn", sessionID: "2b3c9f1e-1111-4222-8333-444455556666",
			detail: "type=retry_churn confidence=0.75", tier: "estimated"})
	})
	if !ok {
		t.Fatal("plan handed off")
	}
	e.runCompressionEvent(p)
	db, _ := pyConnectRO(path, time.Second)
	defer db.close()
	row, err := db.queryRow("SELECT session_id, session_uuid, feature, command_pattern, original_tokens, compressed_tokens, " +
		"compression_ratio, quality_preserved, verified, detail, model, tier, origin FROM compression_events")
	if err != nil || row == nil {
		t.Fatalf("row %v %v", row, err)
	}
	want := []any{"2b3c9f1e-1111-4222-8333-444455556666", "2b3c9f1e-1111-4222-8333-444455556666", "loop_detection", nil,
		int64(607), int64(5), 0.9918, int64(0), int64(0), "type=retry_churn confidence=0.75", "opus", "estimated", "local"}
	for i := range want {
		if row[i] != want[i] {
			t.Errorf("col %d = %#v, want %#v", i, row[i], want[i])
		}
	}
}

func TestPtQualityTrendsNotReady(t *testing.T) {
	for name, extra := range map[string]string{
		"pending session_uuid backfill": "INSERT INTO session_log (jsonl_path) VALUES ('C:/x/2b3c9f1e-1111-4222-8333-444455556666.jsonl')",
		"pending platform backfill":     "INSERT INTO session_log (jsonl_path, session_uuid) VALUES ('C:\\Users\\a\\.claude\\projects\\p\\u.jsonl', 'u')",
		"pending unjoinable backfill":   "INSERT INTO savings_events (session_id) VALUES ('abc123')",
		"pending ce uuid backfill":      "INSERT INTO compression_events (session_id) VALUES ('2b3c9f1e-1111-4222-8333-444455556666')",
		"missing marker":                "DELETE FROM schema_migrations WHERE name='activity_dating_v1'",
	} {
		e := newPtQTestEnv(t, nil)
		ptQSeedTrends(t, e, extra)
		if e.trendsReady() {
			t.Errorf("%s: must not be ready", name)
		}
	}
	e := newPtQTestEnv(t, nil)
	ptQSeedTrends(t, e, "INSERT INTO savings_events (session_id, unjoinable) VALUES ('abc123', 1)")
	if !e.trendsReady() {
		t.Error("an unjoinable row already flagged changes nothing")
	}
}

func TestPtQualityResolveSessionModel(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	sid := "2b3c9f1e-1111-4222-8333-444455556666"
	ptQWrite(t, filepath.Join(e.claudeDir, "projects", "p", sid+".jsonl"), strings.Join([]string{
		`{"message":{"model":"claude-sonnet-4-6"}}`, `{"message":{"model":"claude-opus-5-5"}}`,
		`{"message":{"model":"claude-opus-5-5"}}`, `{"message":{"model":"<synthetic>"}}`, `not json`}, "\n"))
	if got, ok := ptQTry(func() string { return e.resolveSessionModel(sid) }); !ok || got != "opus" {
		t.Errorf("tier 1: %q %v", got, ok)
	}
	env := newPtQTestEnv(t, map[string]string{"ANTHROPIC_MODEL": "claude-haiku-5-5"})
	if got, ok := ptQTry(func() string { return env.resolveSessionModel("nope-123456") }); !ok || got != "haiku" {
		t.Errorf("tier 2: %q %v", got, ok)
	}
	if _, ok := ptQTry(func() string { return newPtQTestEnv(t, nil).resolveSessionModel("nope-123456") }); ok {
		t.Error("tier 3 (the session_activity view) must hand off")
	}
	if got := ptQNormalizeModelName("claude-sonnet-4-6"); got != "sonnet_legacy" {
		t.Errorf("sonnet 4.6: %s", got)
	}
}
