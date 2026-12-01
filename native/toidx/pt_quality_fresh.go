package main

// pt_quality_fresh.go: _maybe_fresh_session_nudge's message (quality_archive.py
// 4580-4727): the tokens a fresh session reclaims and the per-turn dollar
// estimate with its break-even. The rate card comes from the bundled
// pricing/prices.json (Python merges it over the literals in measure.py, and a
// regression test pins literal == bundled), so a call that would need the
// literals instead (bundled prices disabled, pinned as-of date, a file
// override, a missing or unusable file, a model without a card) hands off.

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	ptQFreshLeanBlockTokens  = 1000    // measure._FRESH_NUDGE_LEAN_BLOCK_TOKENS
	ptQCheckpointRecoveryCap = 200_000 // measure._CHECKPOINT_RECOVERY_TOKEN_CAP
	ptQPricesFileMax         = 2 * 1024 * 1024
)

var ptQPriceKeyRe = mustPy(`^[a-z0-9][a-z0-9._-]{0,63}$`, 0)

// ptQRate is the three rates the economics read (USD per million tokens).
type ptQRate struct{ in, cacheRead, cacheWrite float64 }

// pricingTier is _load_pricing_tier(): config.json's pricing_tier when it
// names a known tier, else "anthropic".
func (e *ptQEnv) pricingTier() string {
	if v, ok := ptQGet(e.readConfig(), "pricing_tier", nil).(string); ok {
		switch v {
		case "anthropic", "vertex-global", "vertex-regional", "bedrock":
			return v
		}
	}
	return "anthropic"
}

// priceCard is PRICING_TIERS[tier]["claude_models"].get(model, ...get("sonnet", {}))
// reduced to in / cache_read / cache_write, read from the bundled prices.
func (e *ptQEnv) priceCard(model, tier string) ptQRate {
	if e.envOr("TOKEN_OPTIMIZER_PRICING_AS_OF") != "" {
		ptQFail("pricing pinned to a date: the built-in rate literals apply")
	}
	if pyStrip(e.envOr("TOKEN_OPTIMIZER_BUNDLED_PRICES")) == "0" {
		ptQFail("bundled prices disabled: the built-in rate literals apply")
	}
	if pyStrip(e.envOr("TOKEN_OPTIMIZER_PRICES_FILE")) != "" {
		ptQFail("prices file override")
	}
	if ptPluginRoot == "" {
		ptQFail("no plugin root to find pricing/prices.json")
	}
	path := filepath.Join(ptPluginRoot, "skills", "token-optimizer", "pricing", "prices.json")
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > ptQPricesFileMax {
		ptQFail("prices.json unavailable")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		ptQFail("prices.json unreadable")
	}
	doc, err := pyJSONLoads(string(raw))
	root, isObj := doc.(pyObj)
	if err != nil || !isObj {
		ptQFail("prices.json not an object")
	}
	schema, _ := pyObjGet(root, "schema")
	if !ptQIsNumber(schema) {
		ptQFail("prices.json schema")
	}
	if sv, st := pyFloatAny(schema); st != pyFloatOK || sv != 1 {
		ptQFail("prices.json schema")
	}
	cards, _ := ptQGet(root, "anthropic", nil).(pyObj)
	card, ok := ptQCleanCard(cards, model)
	if !ok {
		if card, ok = ptQCleanCard(cards, "sonnet"); !ok {
			ptQFail("no rate card for the session model and no sonnet card")
		}
		// A model that is only in the literals would be priced there: prices.json
		// mirrors them, so the file's absence of the key means no card at all.
	}
	mult := 1.0
	if tier == "vertex-regional" {
		mult = 1.1
	}
	adj := func(v float64) float64 { return pyRoundN(pyFl(v*mult), 6).float() }
	in := adj(card["input"])
	cr, cw := in, in
	if v := adj(card["cache_read"]); v != 0 {
		cr = v
	}
	if v := adj(card["cache_write"]); v != 0 {
		cw = v
	}
	return ptQRate{in: in, cacheRead: cr, cacheWrite: cw}
}

// ptQCleanCard is _clean_price_cards for one key plus the cache defaults of
// _apply_bundled_prices; ok=false when Python would not keep the card.
func ptQCleanCard(cards pyObj, key string) (map[string]float64, bool) {
	raw, ok := ptQGet(cards, key, nil).(pyObj)
	if !ok || pyMatch(ptQPriceKeyRe, key) == nil {
		return nil, false
	}
	out := map[string]float64{}
	for _, f := range []string{"input", "output", "cache_read", "cache_write", "cache_write_1h"} {
		v, has := pyObjGet(raw, f)
		if !has || v == nil {
			continue
		}
		if _, isBool := v.(bool); isBool {
			return nil, false
		}
		x, st := pyFloatAny(v)
		if _, isStr := v.(string); isStr || st != pyFloatOK || math.IsNaN(x) || math.IsInf(x, 0) || x < 0 || x > 1000 {
			return nil, false
		}
		out[f] = x
	}
	if _, hasIn := out["input"]; !hasIn {
		return nil, false
	}
	if _, hasOut := out["output"]; !hasOut {
		return nil, false
	}
	if _, has := out["cache_read"]; !has {
		out["cache_read"] = pyRoundN(pyFl(out["input"]*0.1), 6).float()
	}
	if _, has := out["cache_write"]; !has {
		out["cache_write"] = pyRoundN(pyFl(out["input"]*1.25), 6).float()
	}
	return out, true
}

// freshSavingsEstimate is _fresh_session_savings_estimate(fill_pct, window).
func (e *ptQEnv) freshSavingsEstimate(fill, window any) int64 {
	var w int64
	switch x := window.(type) {
	case nil:
	case bool:
		if x {
			w = 1
		}
	case int64:
		w = x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			ptQFail("model_context_window not finite")
		}
		w = int64(x)
	default:
		ptQFail("model_context_window of an unusual type")
	}
	if w <= 0 {
		w, _ = e.detectContextWindow()
	}
	pct := 0.0
	if ptQTruthy(fill) {
		f, st := pyFloatAny(fill)
		if st != pyFloatOK {
			ptQFail("fill_pct is not a number")
		}
		pct = f
	}
	cur := int64(math.Max(0.0, math.Min(100.0, pct)) / 100.0 * float64(w))
	return max(0, cur-ptQFreshLeanBlockTokens)
}

// checkpointRestoreRecoveryTokens is continuity._checkpoint_restore_recovery_tokens.
// It reads the session store's repeatedly-read files; a store that does not
// exist yet (Python would create it) or that cannot be read hands off.
func (e *ptQEnv) checkpointRestoreRecoveryTokens(sid string, floor int64) int64 {
	floor = max(0, floor)
	if sid == "" {
		return floor
	}
	if !ptSessionIDOK(sid) {
		ptQFail("session store id Python would replace")
	}
	trends, ok := e.trendsDB() // TRENDS_DB lives in SNAPSHOT_DIR, where the session stores are
	if !ok {
		ptQFail("snapshot dir this port cannot resolve")
	}
	path := filepath.Join(filepath.Dir(trends), "session-store", sid+".db")
	if !ptQExists(path) {
		ptQFail("session store not created yet")
	}
	db, ok := pyConnectRO(path, time.Second)
	if !ok {
		ptQFail("session store unreadable")
	}
	defer db.close()
	rows, err := db.query("SELECT COALESCE(tokens_est, 0) FROM file_reads WHERE read_count >= 2 ORDER BY last_access DESC LIMIT 25")
	if err != nil {
		ptQFail("session store query")
	}
	var active int64
	for _, r := range rows {
		switch v := r[0].(type) {
		case int64:
			active += v
		default:
			ptQFail("tokens_est of an unusual type")
		}
	}
	return min(ptQCheckpointRecoveryCap, max(floor, active))
}

// freshTurnEconomics is _fresh_session_turn_economics: dollars saved per turn
// and the turns that repay the one-time cost (0 = None).
func (e *ptQEnv) freshTurnEconomics(saved int64, sid string) (perTurn float64, breakeven int64) {
	rate := e.priceCard(e.resolveSessionModel(sid), e.pricingTier())
	rebuild := e.checkpointRestoreRecoveryTokens(sid, ptQFreshLeanBlockTokens)
	perTurn = math.Max(0.0, float64(max(0, saved)-rebuild)*rate.cacheRead/1_000_000)
	oneTime := (float64(ptQFreshLeanBlockTokens)*rate.cacheWrite + float64(rebuild)*rate.in) / 1_000_000
	if perTurn > 0 {
		breakeven = max(1, int64(math.Ceil(oneTime/perTurn)))
	}
	return perTurn, breakeven
}

// freshNudgeMessage is the systemMessage text of _maybe_fresh_session_nudge.
func (e *ptQEnv) freshNudgeMessage(result pyObj, score any, saved int64, sid string) string {
	savedStr := "~" + strconv.FormatInt(saved, 10)
	if saved >= 1000 {
		savedStr = "~" + strconv.FormatInt(saved/1000, 10) + "K"
	}
	perTurn, breakeven := e.freshTurnEconomics(saved, sid)
	cost := ""
	if perTurn >= 0.001 {
		per := "<$0.01"
		if perTurn >= 0.01 {
			per = fmt.Sprintf("$%.2f", perTurn)
		}
		be := ""
		if breakeven != 0 {
			plural := "s"
			if breakeven == 1 {
				plural = ""
			}
			be = ", pays back after ~" + strconv.FormatInt(breakeven, 10) + " turn" + plural
		}
		cost = " (saves ~" + per + " per turn" + be + ", est.)"
	}
	// _model_window_fill: the share of the model window when a reduced compact
	// window is in play, else fill_pct; fill_pct itself when that is no number.
	shown := ptQGet(result, "fill_pct", nil)
	if mf := ptQGet(result, "model_fill_pct", nil); ptQTruthy(ptQGet(result, "compact_window_reduced", nil)) && ptQIsNumber(mf) {
		shown = mf
	}
	if !ptQIsNumber(shown) {
		shown = ptQGet(result, "fill_pct", int64(0))
		if !ptQIsNumber(shown) {
			ptQFail("fill_pct is not a number")
		}
	}
	f, st := pyFloatAny(shown)
	if st != pyFloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		ptQFail("fill share not finite")
	}
	whole := int64(f)
	if n, isInt := shown.(int64); isInt {
		whole = n
	}
	return "[Token Optimizer] " + strconv.FormatInt(whole, 10) + "% full, quality " + ptQStr(score) + ". " +
		"Fresh session reclaims " + savedStr + cost + ". " +
		"Say \"continue this\"."
}

// ptQIsNumber is isinstance(v, (int, float)) for a JSON-decoded value, bool
// excluded (a bool here is an oddity this port hands off on, not judges).
func ptQIsNumber(v any) bool {
	switch v.(type) {
	case int64, int, float64, json.Number:
		return true
	case bool:
		ptQFail("a bool where a number is expected")
	}
	return false
}
