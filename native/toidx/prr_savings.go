package main

// prr_savings.go: read_cache._log_savings_event, the savings_events row of the
// Read hook's measured removals (structure map, redundant block, .contextignore
// block). It prices the tokens at the session's model: measure's
// _resolve_session_model (the session transcript, then CLAUDE_MODEL /
// ANTHROPIC_MODEL; a model only the trends view could name goes to Python) and
// _estimate_compression_cost_per_mtok (the input rate of that model's card in
// pricing/prices.json under the default "anthropic" tier; a custom tier, prices
// file or pricing date goes to Python).

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// prrTry runs f and reports false when it gave up through ptQFail.
func prrTry[T any](f func() T) (v T, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(ptQUnsure); !is {
				panic(r)
			}
			ok = false
		}
	}()
	return f(), true
}

// prrSessionModel is pricing._resolve_session_model(session_id) for its first
// two tiers.
func prrSessionModel(sessionID string) (string, bool) {
	home, ok := ptClaudeHome()
	if !ok {
		return "", false
	}
	if sessionID != "" {
		sid := ptSanitizeSessionID(sessionID)
		matches, _ := filepath.Glob(filepath.Join(home, "projects", "*", sid+".jsonl"))
		sort.Slice(matches, func(i, j int) bool {
			a, b := strings.ToLower(matches[i]), strings.ToLower(matches[j])
			if a != b {
				return a < b
			}
			return matches[i] < matches[j]
		})
		if len(matches) > 0 {
			model, ok := prrTry(func() string { return ptQDominantModel(matches[0]) })
			if !ok {
				return "", false
			}
			if model != "" {
				return model, true
			}
		} else if _, err := os.Stat(filepath.Join(home, "projects", sid+".jsonl")); err == nil {
			return "", false // a transcript find_projects_dir may name
		}
	}
	env := os.Getenv("CLAUDE_MODEL")
	if env == "" {
		env = os.Getenv("ANTHROPIC_MODEL")
	}
	if env != "" {
		n, ok := prrTry(func() string { return ptQNormalizeModelName(env) })
		if !ok {
			return "", false
		}
		switch n {
		case "opus", "sonnet", "haiku":
			return n, true
		}
	}
	return "", false // the trends session_activity view
}

var prrPriceKeyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// prrCostPerMtok is savings._estimate_compression_cost_per_mtok(model) for a
// family name, under the anthropic tier priced from the bundled prices file.
func prrCostPerMtok(model string) (float64, bool) {
	key := model
	switch model {
	case "fable", "opus", "sonnet", "haiku":
	case "sonnet_legacy":
		key = "sonnet" // _claude_price_key falls back to _normalize_model_name("sonnet_legacy")
	default:
		return 0, false
	}
	if pyStrip(os.Getenv("TOKEN_OPTIMIZER_PRICES_FILE")) != "" || os.Getenv("TOKEN_OPTIMIZER_PRICING_AS_OF") != "" ||
		pyStrip(os.Getenv("TOKEN_OPTIMIZER_BUNDLED_PRICES")) == "0" {
		return 0, false
	}
	// A configured pricing tier (config.json of the user or the plugin data).
	home, ok := ptClaudeHome()
	if !ok {
		return 0, false
	}
	paths := []string{filepath.Join(home, "token-optimizer", "config.json")}
	pd, ok := ptPluginDataDir()
	if !ok {
		return 0, false
	}
	if pd != "" {
		paths = append(paths, filepath.Join(pd, "config", "config.json"))
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return 0, false
		}
		if strings.Contains(string(data), "pricing_tier") {
			return 0, false
		}
	}
	if ptPluginRoot == "" {
		return 0, false
	}
	pricesPath := filepath.Join(ptPluginRoot, "skills", "token-optimizer", "pricing", "prices.json")
	st, err := os.Stat(pricesPath)
	if err != nil || st.Size() > 2*1024*1024 {
		return 0, false
	}
	doc, ok := loadJSONObject(pricesPath, 2*1024*1024)
	if !ok {
		return 0, false
	}
	if sc, isNum := doc["schema"].(json.Number); !isNum || sc != "1" {
		return 0, false
	}
	section, ok := doc["anthropic"].(map[string]any)
	if !ok || !prrPriceKeyRe.MatchString(key) {
		return 0, false
	}
	card, ok := section[key].(map[string]any)
	if !ok {
		return 0, false
	}
	// _clean_price_cards: finite, non-negative, at most 1000, input and output present.
	vals := map[string]float64{}
	for _, field := range []string{"input", "output", "cache_read", "cache_write", "cache_write_1h"} {
		raw, present := card[field]
		if !present || raw == nil {
			continue
		}
		n, isNum := raw.(json.Number)
		if !isNum {
			return 0, false // a dropped card: Python falls back to its built-in table
		}
		f := pyFloatOf(n)
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1000 {
			return 0, false
		}
		vals[field] = f
	}
	in, hasIn := vals["input"]
	if _, hasOut := vals["output"]; !hasIn || !hasOut {
		return 0, false
	}
	rate := pyRoundN(pyFl(in*1.0), 6).value()
	f, isF := rate.(float64)
	if !isF {
		return 0, false
	}
	return f, true
}

// prrSavings is one planned savings_events row.
type prrSavings struct {
	eventType, sessionID, detail, model string
	tokens                              int64
	cost                                float64
	uuid                                any
	unjoinable                          int64
}

// prrPlanSavings plans _log_savings_event; (nil, true) when nothing is written
// (tokens <= 0), ok=false when a step is not reproduced.
func prrPlanSavings(eventType string, tokens int64, sessionID, detail string) (*prrSavings, bool) {
	if tokens <= 0 {
		return nil, true
	}
	model, ok := prrSessionModel(sessionID)
	if !ok {
		prrHandOff("savings_model")
		return nil, false
	}
	rate, ok := prrCostPerMtok(model)
	if !ok {
		prrHandOff("savings_price")
		return nil, false
	}
	s := &prrSavings{eventType: eventType, sessionID: sessionID, detail: detail, model: model, tokens: tokens,
		cost: float64(tokens) * rate / 1_000_000}
	// _extract_session_uuid_rc
	switch {
	case sessionID == "" || sessionID == "unknown" || sessionID == "test-123" || sessionID == "perf_test" || sessionID == "regtest" || sessionID == "demo":
	case ptIsUUID(sessionID):
		s.uuid = sessionID
	case pyStrLen(sessionID) <= 20 && !strings.Contains(sessionID, "-"):
		s.unjoinable = 1
	}
	return s, true
}

const prrSavingsSchema = `
CREATE TABLE IF NOT EXISTS savings_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp TEXT NOT NULL,
    event_type TEXT NOT NULL,
    tokens_saved INTEGER DEFAULT 0,
    cost_saved_usd REAL DEFAULT 0.0,
    session_id TEXT,
    session_uuid TEXT,
    detail TEXT,
    model TEXT,
    unjoinable INTEGER DEFAULT 0
);
`

// write is the body of _log_savings_event after the planning; true when the
// row was read back.
func (s *prrSavings) write(snap string) bool {
	if s == nil {
		return false
	}
	if err := pyMkdir(snap, 0o777); err != nil {
		return false
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 5*time.Second, false)
	if err != nil {
		return false
	}
	defer db.close()
	if _, err := db.query("PRAGMA journal_mode=WAL"); err != nil {
		return false
	}
	if _, err := db.exec("PRAGMA busy_timeout=5000"); err != nil {
		return false
	}
	if err := db.script(prrSavingsSchema); err != nil {
		return false
	}
	verified := false
	if rows, err := db.query("PRAGMA table_info(savings_events)"); err == nil {
		cols := map[string]bool{}
		for _, r := range rows {
			if n, ok := r[1].(string); ok {
				cols[n] = true
			}
		}
		verified = true
		for _, add := range [][2]string{{"model", "TEXT"}, {"session_uuid", "TEXT"}, {"unjoinable", "INTEGER DEFAULT 0"}, {"origin", "TEXT"}} {
			if !cols[add[0]] {
				if _, err := db.exec("ALTER TABLE savings_events ADD COLUMN " + add[0] + " " + add[1]); err != nil {
					verified = false
					break
				}
			}
		}
	}
	now := ptPyNowISO(time.Now())
	var err2 error
	if verified {
		_, err2 = db.exec("INSERT INTO savings_events "+
			"(timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, detail, model, unjoinable, origin) "+
			"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			now, s.eventType, s.tokens, s.cost, s.sessionID, s.uuid, s.detail, s.model, s.unjoinable, "local")
	} else {
		_, err2 = db.exec("INSERT INTO savings_events "+
			"(timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, detail, model, unjoinable) "+
			"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
			now, s.eventType, s.tokens, s.cost, s.sessionID, s.uuid, s.detail, s.model, s.unjoinable)
	}
	if err2 != nil {
		_ = db.rollback()
		return false
	}
	if err := db.commit(); err != nil {
		_ = db.rollback()
		return false
	}
	row, err := db.queryRow("SELECT 1 FROM savings_events WHERE rowid = last_insert_rowid()")
	return err == nil && row != nil
}
