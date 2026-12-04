package main

// ups_resume_book.go: the savings row of a lean resume
// (continuity._log_resume_lean_savings -> trends._log_savings_event): the
// rate card of the avoided reload (the family card of the target's model, then
// the exact card of the model its session_log row recorded) and the INSERT.
//
// The rate cards come from the bundled pricing/prices.json exactly as in
// pt_quality_fresh.go (Python merges it over its literals, and a test pins
// literal == bundled): a call that would need the literals instead hands off.

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// upsPriceTables is PRICING_TIERS[tier]["claude_models"] and ["claude_models_lc"].
type upsPriceTables struct {
	models, lc map[string]map[string]float64
}

// upsPriceTables loads the bundled cards of a tier (defaults, tier multiplier).
func (e *ptQEnv) upsPriceTables(tier string) upsPriceTables {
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
	mult := 1.0
	if tier == "vertex-regional" {
		mult = 1.1
	}
	adj := func(v float64) float64 { return pyRoundN(pyFl(v*mult), 6).float() }
	load := func(section string) map[string]map[string]float64 {
		out := map[string]map[string]float64{}
		cards, _ := ptQGet(root, section, nil).(pyObj)
		for _, kv := range cards {
			card, ok := ptQCleanCard(cards, kv.k)
			if !ok {
				continue
			}
			if _, has := card["cache_write_1h"]; !has {
				card["cache_write_1h"] = pyRoundN(pyFl(card["input"]*2), 6).float()
			}
			tuned := map[string]float64{}
			for f, v := range card {
				tuned[f] = adj(v)
			}
			out[kv.k] = tuned
		}
		return out
	}
	return upsPriceTables{models: load("anthropic"), lc: load("anthropic_long_context")}
}

var (
	upsLegacyIDRe   = mustPy(`claude-(\d)(?:[-.](\d))?-(opus|sonnet|haiku)(?![a-z])`, 0)
	upsGenerationRe = mustPy(`(fable|mythos|opus|sonnet|haiku)[-._]?(\d+)(?:[-._](\d{1,2}))?(?![0-9])`, 0)
)

// upsClaudePriceKey is sessions._claude_price_key(model_id, claude_models) ("" for None).
func upsClaudePriceKey(model string, models map[string]map[string]float64) string {
	if model == "" {
		return ""
	}
	lower := ptQLower(model)
	if m := pySearch(upsLegacyIDRe, lower); m != nil {
		major, _ := ptQGroup(m, 1)
		minor, _ := ptQGroup(m, 2)
		family, _ := ptQGroup(m, 3)
		keys := []string{family + "_" + major}
		if minor != "" {
			keys = []string{family + "_" + major + "_" + minor, family + "_" + major}
		}
		for _, k := range keys {
			if _, has := models[k]; has {
				return k
			}
		}
		return ptQNormalizeModelName(model)
	}
	if m := pySearch(upsGenerationRe, lower); m != nil {
		family, _ := ptQGroup(m, 1)
		major, _ := ptQGroup(m, 2)
		minor, _ := ptQGroup(m, 3)
		families := []string{family}
		if family == "mythos" {
			families = []string{"mythos", "fable"}
		}
		for _, fam := range families {
			keys := []string{fam + "_" + major}
			if minor != "" {
				keys = []string{fam + "_" + major + "_" + minor, fam + "_" + major}
			}
			for _, k := range keys {
				if _, has := models[k]; has {
					return k
				}
			}
		}
		if family == "mythos" {
			if _, has := models["fable"]; has {
				return "fable"
			}
		}
	} else if strings.Contains(lower, "mythos") {
		if _, has := models["fable"]; has {
			return "fable"
		}
	}
	return ptQNormalizeModelName(model)
}

var (
	upsExactSuffixA = regexp.MustCompile(`(?:-v[0-9]+:[0-9]+|@[0-9]{8})$`)
	upsExactSuffixB = regexp.MustCompile(`-(?:[0-9]{8}|[0-9]{4}-[0-9]{2}-[0-9]{2})$`)
	upsExactLegacy  = regexp.MustCompile(`^([0-9]+)(?:[-.]([0-9]+))?-(opus|sonnet|haiku)$`)
)

// upsExactCard is savings._counted_exact_card(model, tier_data, prompt_tokens):
// without a prompt length (nil) a card that also has a long-context table is
// not resolved.
func upsExactCard(model string, t upsPriceTables, prompt *int64) map[string]float64 {
	if model == "" {
		return nil
	}
	value := ptStripProviderPrefixes(model)
	value = upsExactSuffixA.ReplaceAllString(value, "")
	value = upsExactSuffixB.ReplaceAllString(value, "")
	value = strings.TrimPrefix(value, "claude-")
	if value == "mythos" {
		value = "fable"
	}
	key := strings.ReplaceAll(strings.ReplaceAll(value, "-", "_"), ".", "_")
	if strings.HasPrefix(key, "mythos_") {
		key = "fable_" + key[len("mythos_"):]
	}
	pick := func(k string) (map[string]float64, bool) {
		card, has := t.models[k]
		if !has {
			return nil, false
		}
		if lcCard, long := t.lc[k]; long {
			if prompt == nil {
				return nil, true // prompt_tokens is None: not resolved
			}
			if *prompt > 100_000 { // ANTHROPIC_LONG_CONTEXT_INPUT_THRESHOLD
				return lcCard, true
			}
		}
		return card, true
	}
	if card, has := pick(key); has {
		return card
	}
	if m := upsExactLegacy.FindStringSubmatch(value); m != nil {
		major, minor, family := m[1], m[2], m[3]
		k := family + "_" + major
		if minor != "" {
			k += "_" + minor
		}
		if card, has := pick(k); has {
			return card
		}
		if major == "3" && family == "sonnet" && (minor == "" || minor == "5" || minor == "7") {
			return t.models["sonnet_legacy"]
		}
	}
	return nil
}

// upsExactRate is counted_pricing_v5.resume_lean_log_rate for an open
// session_log: the rate on the exact card of the model the session recorded,
// 0 for None.
func (e *ptQEnv) upsExactRate(sidSafe, family, rateKey string, t upsPriceTables) float64 {
	path, ok := e.trendsDB()
	if !ok {
		return 0
	}
	db, ok := pyConnectRO(path, time.Second)
	if !ok {
		return 0 // _open_trends_db_readonly raised: the family card stays
	}
	defer db.close()
	row, err := db.queryRow("SELECT model_usage_breakdown_json FROM session_log WHERE session_uuid = ? ORDER BY id DESC LIMIT 1", sidSafe)
	if err != nil || row == nil || !ptQTruthy(row[0]) {
		return 0
	}
	text, isStr := row[0].(string)
	if !isStr {
		ptQFail("model_usage_breakdown_json that is not text")
	}
	v, err := pyJSONLoads(text)
	if err == errPyJSONUnsure {
		ptQFail("model_usage_breakdown_json this port cannot judge")
	}
	breakdown, isObj := v.(pyObj)
	if err != nil || !isObj {
		return 0
	}
	type sized struct {
		total int64
		model string
	}
	var all []sized
	for _, kv := range breakdown {
		if kv.k == "" || strings.HasPrefix(kv.k, "<") {
			continue
		}
		var total int64
		if parts, isParts := kv.v.(pyObj); isParts {
			for _, p := range parts {
				n, isNum := p.v.(json.Number)
				if !isNum || !pyNumberIsInt(n) {
					continue
				}
				x, err := strconv.ParseInt(string(n), 10, 64)
				if err != nil {
					ptQFail("breakdown token count outside int64")
				}
				if x > 0 {
					total += x
				}
			}
		}
		if total > 0 {
			all = append(all, sized{total, kv.k})
		}
	}
	if family != "" {
		fam := ptQLower(family)
		var same []sized
		for _, it := range all {
			if strings.Contains(ptQLower(it.model), fam) {
				same = append(same, it)
			}
		}
		switch {
		case len(same) > 0:
			all = same
		case fam == "opus" || fam == "sonnet" || fam == "haiku" || fam == "fable" || fam == "mythos":
			return 0
		}
	}
	if len(all) == 0 {
		return 0
	}
	best := all[0]
	for _, it := range all[1:] {
		if it.total > best.total || (it.total == best.total && it.model > best.model) {
			best = it
		}
	}
	card := upsExactCard(best.model, t, nil)
	rate, has := card[rateKey]
	if rateKey == "cache_write_1h" && (!has || math.IsNaN(rate) || math.IsInf(rate, 0)) {
		rate, has = card["cache_write"]
	}
	if !has || math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 {
		return 0
	}
	return rate
}

// upsResumeBook is one planned resume_lean savings row.
type upsResumeBook struct {
	sid, detail, model string
	tokens             int64
	cost               float64
	uuid               any
	unjoinable         int64
}

// upsPlanResumeBook plans _log_resume_lean_savings once the decisions that
// write nothing are past (ups_resume_credit.go).
func (e *ptQEnv) upsPlanResumeBook(sidSafe, receiver string, saved int64, turn upsLastTurn) *upsResumeBook {
	if !e.trendsReady() {
		ptQFail("trends.db that _init_trends_db would still migrate or create")
	}
	warm := turn.haveAge && turn.age < 3600
	rateKey, basis := "cache_write_1h", "cold 1h cache-write"
	if warm {
		rateKey, basis = "cache_read", "warm cache-read"
	}
	model := turn.model
	if model == "" {
		model = e.resolveSessionModel(sidSafe)
	}
	tier := e.pricingTier()
	tables := e.upsPriceTables(tier)
	card, has := tables.models[model]
	if !has {
		card = tables.models["sonnet"]
	}
	perMtok := card[rateKey]
	if perMtok == 0 {
		in, hasIn := card["input"]
		if !hasIn {
			in = 3.0
		}
		perMtok = in
	}
	if r := e.upsExactRate(sidSafe, model, rateKey, tables); r != 0 {
		perMtok = r
	}
	detail := "lean resume vs --resume reload of last-turn context (" + basis + ", $" + pyFloatStr(perMtok) + "/MTok)"
	if receiver != "" {
		detail += " receiver=" + ptSanitizeSessionID(receiver)
	}
	stored := upsClaudePriceKey(model, tables.models)
	if stored == "" {
		stored = "sonnet"
	}
	b := &upsResumeBook{sid: sidSafe, detail: detail, model: stored, tokens: saved, cost: float64(saved) * perMtok / 1e6}
	if u := ptExtractSessionUUID(sidSafe); u != "" {
		b.uuid = u
	} else {
		switch sidSafe {
		case "", "unknown", "test-123", "perf_test", "regtest", "demo":
		default:
			if pyStrLen(sidSafe) <= 20 && !strings.Contains(sidSafe, "-") {
				b.unjoinable = 1
			}
		}
	}
	return b
}

// run is the INSERT of _log_savings_event (errors are swallowed, as in Python).
func (b *upsResumeBook) run(e *ptQEnv) {
	if b == nil {
		return
	}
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
	_, err = db.exec("INSERT INTO savings_events "+
		"(timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, detail, model, unjoinable, origin) "+
		"SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE NOT EXISTS "+
		"(SELECT 1 FROM savings_events WHERE event_type='resume_lean' AND (session_id=? OR session_uuid=?))",
		ptPyNowISO(time.Now()), "resume_lean", b.tokens, b.cost, b.sid, b.uuid, b.detail, b.model, b.unjoinable, "local", b.sid, b.sid)
	if err != nil {
		_ = db.rollback()
		return
	}
	_ = db.commit()
}
