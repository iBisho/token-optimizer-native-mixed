package main

// pt_quality_trends.go: trends._log_compression_event (trends.py 1516-1583)
// for the quality tick's events (loop detection, quality and fresh-session
// nudges, slice B4 of posttool-spec.md section 13), with what it reaches:
// _init_trends_db (trends.py 763-1183), pricing._resolve_session_model
// (pricing.py 306-) and sessions._normalize_model_name (sessions.py 1150).
//
// _init_trends_db creates and migrates the whole trends schema (measure._SCHEMA
// plus dozens of migrations, backfills and one-time repairs). This port runs
// only on a database those have already brought to the current shape (the
// state of every install where measure.py has run once): every table, index,
// column and one-time marker in place, WAL mode, and no per-call backfill that
// would change a row. On such a database _init_trends_db changes nothing, so
// the INSERT is the whole effect. Anything else hands the tick to Python.

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

var ptQTrendsTables = []string{"counted_reread", "session_log", "session_log_aliases", "usage_request_claims",
	"daily_stats", "skill_daily", "model_daily", "subagent_daily", "savings_events", "compression_events",
	"schema_migrations", "token_optimizer_meta"}

var ptQTrendsIndexes = []string{"idx_counted_reread_session", "idx_usage_request_claims_owner", "idx_session_log_date",
	"idx_session_log_date_collected", "idx_savings_events_ts", "idx_compression_events_ts",
	"idx_session_log_uuid_date", "idx_session_log_resume_activity", "idx_savings_events_uuid",
	"idx_savings_events_pause_key", "idx_compression_events_uuid", "idx_compression_events_feature_tier",
	"idx_compression_events_session_feature_ts", "idx_savings_events_session_type_ts"}

var ptQTrendsColumns = map[string][]string{
	"session_log": {"slug", "topic", "cache_create_1h_tokens", "cache_create_5m_tokens", "cache_ttl_scanned",
		"avg_call_gap_seconds", "max_call_gap_seconds", "p95_call_gap_seconds", "model_usage_breakdown_json",
		"all_model_usage_json", "quality_score", "quality_grade", "stale_waste_tokens", "session_uuid", "cost_usd",
		"cost_source", "credits", "platform", "incomplete", "is_sidechain", "sidechain_reason",
		"reported_input_tokens", "reported_output_tokens", "reported_model_usage_json", "daily_usage_json", "origin",
		"usage_parser_version", "first_activity_day", "last_activity_day", "transcript_mtime",
		"parent_daily_usage_json", "daily_calls_json", "daily_metrics_json", "jsonl_path"},
	"usage_request_claims": {"inp", "model", "day"},
	"savings_events":       {"origin", "model", "session_uuid", "unjoinable", "pause_key", "session_id"},
	"compression_events":   {"origin", "session_uuid", "model", "tier", "session_id"},
	"daily_stats":          {"session_count", "total_input", "total_output", "total_duration", "avg_cache_hit", "avg_quality_score", "worst_grade"},
}

// trendsReady: _init_trends_db would change nothing on this database.
func (e *ptQEnv) trendsReady() bool {
	path, ok := e.trendsDB()
	if !ok {
		return false
	}
	if _, err := os.Stat(path); err != nil {
		return false // _init_trends_db would create everything
	}
	db, ok := pyConnectRO(path, 500*time.Millisecond)
	if !ok {
		return false
	}
	defer db.close()
	if row, err := db.queryRow("PRAGMA journal_mode"); err != nil || row == nil || row[0] != "wal" {
		return false
	}
	rows, err := db.query("SELECT type, name FROM sqlite_master")
	if err != nil {
		return false
	}
	have := map[string]bool{}
	for _, r := range rows {
		t, _ := r[0].(string)
		n, _ := r[1].(string)
		have[t+":"+n] = true
	}
	if have["view:session_activity"] {
		return false // ensure_activity_schema drops it
	}
	for _, t := range ptQTrendsTables {
		if !have["table:"+t] {
			return false
		}
	}
	for _, i := range ptQTrendsIndexes {
		if !have["index:"+i] {
			return false
		}
	}
	for table, cols := range ptQTrendsColumns {
		info, err := db.query("PRAGMA table_info(" + table + ")")
		if err != nil {
			return false
		}
		got := map[string]bool{}
		for _, r := range info {
			if n, ok := r[1].(string); ok {
				got[n] = true
			}
		}
		for _, c := range cols {
			if !got[c] {
				return false
			}
		}
	}
	for _, q := range []string{
		"SELECT 1 FROM schema_migrations WHERE name='unmeasured_quality_null_v1'",
		"SELECT 1 FROM schema_migrations WHERE name='activity_dating_v1'",
		"SELECT 1 FROM token_optimizer_meta WHERE key = 'sidechain_classifier_v2_done'",
		"SELECT 1 FROM token_optimizer_meta WHERE key = 'reported_token_backfill_done'",
	} {
		if row, err := db.queryRow(q); err != nil || row == nil {
			return false
		}
	}
	// The per-call backfills must have nothing to change.
	logRows, err := db.query("SELECT session_uuid, jsonl_path FROM session_log " +
		"WHERE (session_uuid IS NULL OR session_uuid LIKE 'rollout-%') AND jsonl_path IS NOT NULL")
	if err != nil {
		return false
	}
	for _, r := range logRows {
		jp, ok := r[1].(string)
		if !ok {
			return false
		}
		stem := pyStem(jp)
		if stem == "" || stem == "unknown" {
			continue
		}
		want := ptExtractSessionUUID(stem)
		if want == "" {
			want = stem
		}
		if cur, _ := r[0].(string); r[0] == nil || cur != want {
			return false
		}
	}
	if strings.TrimSpace(e.envOr("CLAUDE_CONFIG_DIR")) != "" {
		return false // _claude_projects_like_patterns of a relocated config: not ported
	}
	if row, err := db.queryRow("SELECT 1 FROM session_log WHERE platform IS NULL AND (REPLACE(jsonl_path, '\\', '/') LIKE ?) LIMIT 1",
		"%/.claude/projects/%"); err != nil || row != nil {
		return false
	}
	seRows, err := db.query("SELECT session_id, unjoinable FROM savings_events WHERE session_uuid IS NULL AND session_id IS NOT NULL")
	if err != nil {
		return false
	}
	for _, r := range seRows {
		sid, ok := r[0].(string)
		if !ok {
			return false
		}
		if ptExtractSessionUUID(sid) != "" {
			return false
		}
		switch sid {
		case "unknown", "test-123", "perf_test", "regtest", "demo":
			continue
		}
		if sid != "" && pyStrLen(sid) <= 20 && !strings.Contains(sid, "-") {
			if u, ok := r[1].(int64); !ok || u != 1 {
				return false
			}
		}
	}
	ceRows, err := db.query("SELECT session_id FROM compression_events WHERE session_uuid IS NULL AND session_id IS NOT NULL")
	if err != nil {
		return false
	}
	for _, r := range ceRows {
		sid, ok := r[0].(string)
		if !ok || ptExtractSessionUUID(sid) != "" {
			return false
		}
	}
	return true
}

func (e *ptQEnv) envOr(k string) string {
	v, _ := e.env(k)
	return v
}

var ptQSonnetLegacyRe = mustPy(`(?:^|[^0-9])(?:4[-._]?6|4[-._]?5|4[-._]?0|4|3[-._]?7|3[-._]?5|3)(?:[^0-9]|$)`, 0)

// ptQNormalizeModelName is sessions._normalize_model_name ("" for None).
func ptQNormalizeModelName(v any) string {
	m, ok := v.(string)
	if !ok || m == "" || strings.HasPrefix(m, "<") {
		return ""
	}
	l := ptQLower(m)
	switch {
	case strings.Contains(l, "fable"):
		return "fable"
	case strings.Contains(l, "opus"):
		return "opus"
	case strings.Contains(l, "sonnet"):
		if pySearch(ptQSonnetLegacyRe, l) != nil {
			return "sonnet_legacy"
		}
		return "sonnet"
	case strings.Contains(l, "haiku"):
		return "haiku"
	}
	return m
}

// resolveSessionModel is pricing._resolve_session_model(session_id) for the
// first two tiers (the session transcript, CLAUDE_MODEL/ANTHROPIC_MODEL);
// the third (the trends session_activity view) hands off.
func (e *ptQEnv) resolveSessionModel(sessionID string) string {
	if m, ok := e.resolveSessionModelTier12(sessionID); ok {
		return m
	}
	ptQFail("session model from the trends session_activity view")
	return ""
}

// resolveSessionModelTier12 is the first two tiers; ok=false when Python
// would go on to the trends view.
func (e *ptQEnv) resolveSessionModelTier12(sessionID string) (string, bool) {
	if sessionID != "" {
		sid := ptSanitizeSessionID(sessionID)
		matches, _ := filepath.Glob(filepath.Join(e.claudeDir, "projects", "*", sid+".jsonl"))
		// sorted() of WindowsPath compares case-folded parts.
		sort.Slice(matches, func(i, j int) bool {
			a, b := strings.ToLower(matches[i]), strings.ToLower(matches[j])
			if a != b {
				return a < b
			}
			return matches[i] < matches[j]
		})
		if len(matches) > 0 {
			if model := ptQDominantModel(matches[0]); model != "" {
				return model, true
			}
		}
	}
	envModel := e.envOr("CLAUDE_MODEL")
	if envModel == "" {
		envModel = e.envOr("ANTHROPIC_MODEL")
	}
	if envModel != "" {
		switch n := ptQNormalizeModelName(envModel); n {
		case "opus", "sonnet", "haiku":
			return n, true
		}
	}
	return "", false
}

// ptQDominantModel is tier 1: the most frequent normalized message.model of
// the transcript (first seen wins ties), "" when none or unreadable.
func ptQDominantModel(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if !utf8.Valid(data) {
		ptQFail("transcript read with errors=\"replace\"")
	}
	if bytes.Contains(bytes.ReplaceAll(data, []byte("\r\n"), nil), []byte("\r")) {
		ptQFail("bare CR in a transcript read in universal-newline mode")
	}
	counts := map[string]int{}
	var order []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 1<<20), len(data)+1)
	for sc.Scan() {
		v, err := pyJSONLoads(sc.Text())
		if err != nil {
			if err == errPyJSONUnsure {
				ptQFail("transcript JSON this port cannot judge")
			}
			continue
		}
		d, ok := v.(pyObj)
		if !ok {
			continue
		}
		msg, ok := ptQGet(d, "message", nil).(pyObj)
		if !ok {
			continue
		}
		m := ptQGet(msg, "model", nil)
		if !ptQTruthy(m) {
			continue
		}
		if _, isStr := m.(string); !isStr {
			continue // _normalize_model_name(non-str) is None
		}
		n := ptQNormalizeModelName(m)
		if n == "" {
			continue
		}
		if counts[n] == 0 {
			order = append(order, n)
		}
		counts[n]++
	}
	best := ""
	for _, n := range order {
		if best == "" || counts[n] > counts[best] {
			best = n
		}
	}
	return best
}

// ptQCompressionEvent is one trends._log_compression_event call.
type ptQCompressionEvent struct {
	feature                      string
	originalText, compressedText string
	sessionID                    string // "" = None
	detail                       string // "" = None
	verified                     bool
	tier                         string // "" = None
}

// ptQPlannedEvent is the row the call inserts (timestamp added at run time).
type ptQPlannedEvent struct {
	sessionID, sessionUUID, feature, detail, model, tier any
	original, compressed                                 int64
	ratio                                                any
	verified                                             int64
}

// planCompressionEvent resolves everything _log_compression_event computes
// before the INSERT (read-only).
func (e *ptQEnv) planCompressionEvent(ev ptQCompressionEvent) *ptQPlannedEvent {
	if !ptCompressionLogSure() {
		ptQFail("credential redaction this port cannot judge")
	}
	if !e.trendsReady() {
		ptQFail("trends.db that _init_trends_db would still migrate")
	}
	orig, comp := ptEstimateTokens(ev.originalText), ptEstimateTokens(ev.compressedText)
	var ratio any = 0.0
	if orig > 0 {
		ratio = pyRoundN(pyFl(1.0-float64(comp)/float64(orig)), 4).value()
	}
	red := func(s string) string {
		r, ok := redactCredentials(s, false)
		if !ok {
			ptQFail("credential redaction this port cannot judge")
		}
		return r
	}
	p := &ptQPlannedEvent{original: orig, compressed: comp, ratio: ratio}
	p.feature = red(ev.feature)
	sid := ""
	if ev.sessionID != "" {
		sid = red(ev.sessionID)
		p.sessionID = sid
	}
	if ev.detail != "" {
		p.detail = red(ev.detail)
	}
	if u := ptExtractSessionUUID(sid); u != "" {
		p.sessionUUID = u
	}
	p.model = e.resolveSessionModel(sid)
	if ev.verified {
		p.verified = 1
	}
	if ev.tier != "" {
		p.tier = ev.tier
	}
	return p
}

// runCompressionEvent is the INSERT (errors are swallowed, as in Python).
func (e *ptQEnv) runCompressionEvent(p *ptQPlannedEvent) {
	path, ok := e.trendsDB()
	if !ok {
		return
	}
	db, err := pyConnect(path, 5*time.Second, false)
	if err != nil {
		return
	}
	defer db.close()
	_, _ = db.exec("PRAGMA busy_timeout=5000")
	_, err = db.exec("INSERT INTO compression_events "+
		"(timestamp, session_id, session_uuid, feature, command_pattern, original_tokens, "+
		"compressed_tokens, compression_ratio, quality_preserved, verified, detail, model, tier, origin) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		ptPyNowISO(time.Now()), p.sessionID, p.sessionUUID, p.feature, nil, p.original, p.compressed, p.ratio,
		int64(1), p.verified, p.detail, p.model, p.tier, "local") // quality_preserved: the facade's default is True
	if err != nil {
		_ = db.rollback()
		return
	}
	_ = db.commit()
}
