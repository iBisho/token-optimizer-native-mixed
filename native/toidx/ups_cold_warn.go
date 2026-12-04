package main

// ups_cold_warn.go: the "warn" decision of cold_guard.evaluate (Windows, mode
// "warn"): the text with its price-card dollar amount, the marker that stops
// the next prompt of the same idle gap from being told again
// (_publish, under the markers lease), and the "cold_guard" compression event.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var upsColdModelRe = regexp.MustCompile(`^[A-Za-z0-9_.:@/-]{1,160}$`)

// upsColdMarkerPath is _marker_path(directory, session_id).
func upsColdMarkerPath(dir, sid string) string {
	sum := sha256.Sum256([]byte(sid))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".json")
}

// upsColdHasBlocks: _blocks(marker) yields something (a held prompt of the
// "ask" mode is on record).
func upsColdHasBlocks(o pyObj) bool {
	if prior, isList := ptQGet(o, "previous_blocks", []any{}).([]any); isList {
		for _, b := range prior {
			if bo, isObj := b.(pyObj); isObj {
				if _, isNum := ptQGet(bo, "told_at", nil).(json.Number); isNum {
					return true
				}
			}
		}
	}
	if ptQGet(o, "kind", nil) == "block" {
		if _, isNum := ptQGet(o, "told_at", nil).(json.Number); isNum {
			return true
		}
	}
	return false
}

// upsColdWarn is one planned warning: everything evaluate decides before it
// publishes the marker.
type upsColdWarn struct {
	e                 *ptQEnv
	dir, marker       string
	gapKey, stateJSON string
	told              float64
	text              string
	event             *ptQPlannedEvent
}

// upsKeepwarmTTL is cache_policy._keepwarm_ttl_kind(usage) == "1h".
func upsKeepwarmTTL(usage pyObj) string {
	cc, _ := ptQGet(usage, "cache_creation", nil).(pyObj)
	count := func(name string) int64 {
		v := upsPyOr(ptQGet(cc, name, int64(0)), ptQGet(usage, name, int64(0)), int64(0))
		switch x := v.(type) {
		case bool:
			if x {
				return 1
			}
			return 0
		case json.Number:
			if pyNumberIsInt(x) {
				n, err := strconv.ParseInt(string(x), 10, 64)
				if err != nil {
					ptQFail("cache creation count outside int64")
				}
				return n
			}
			f := pyFloatOf(x)
			if math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) >= 1<<62 {
				ptQFail("cache creation count that int() may refuse")
			}
			return int64(f)
		case int64:
			return x
		}
		ptQFail("cache creation count of an unusual type")
		return 0
	}
	h, m := count("ephemeral_1h_input_tokens"), count("ephemeral_5m_input_tokens")
	if h > m {
		return "1h"
	}
	return "5m" // "5m" and "unknown" both price at the 5m write
}

// upsCommas is format(v, ",.<n>f") of an already-fixed decimal string.
func upsCommas(fixed string) string {
	intPart, frac, hasFrac := strings.Cut(fixed, ".")
	neg := strings.HasPrefix(intPart, "-")
	intPart = strings.TrimPrefix(intPart, "-")
	var b strings.Builder
	for i, c := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	out := b.String()
	if neg {
		out = "-" + out
	}
	if hasFrac {
		out += "." + frac
	}
	return out
}

// upsColdTexts is texts(...)["warn"].
func (e *ptQEnv) upsColdTexts(context int64, model any, idle float64, ttl string) string {
	minutes := int64((idle - math.Mod(idle, 60)) / 60)
	hours, mins := minutes/60, minutes%60
	size := upsCommas(strconv.FormatFloat(float64(context)/1000, 'f', 0, 64)) + "K tokens at write price"
	if m, isStr := model.(string); isStr {
		tables := e.upsPriceTables(e.pricingTier())
		ctx := context
		card := upsExactCard(m, tables, &ctx)
		key := "cache_write"
		if ttl == "1h" {
			key = "cache_write_1h"
		}
		if rate, has := card[key]; has && !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate >= 0 {
			size += ", about $" + upsCommas(strconv.FormatFloat(float64(context)*rate/1_000_000, 'f', 2, 64)) + " at API rates"
		}
	}
	cold := "cache went cold (idle " + strconv.FormatInt(hours, 10) + "h " + strconv.FormatInt(mins, 10) + "m)."
	return "Token Optimizer: " + cold + " This message re-reads " + size + ". To be asked first next time: measure.py cold-guard set ask"
}

// upsPlanColdWarn plans the warn decision (read-only).
func (e *ptQEnv) upsPlanColdWarn(dir, marker, sid, projectDir, gapKey string, modelRaw any, usage pyObj, context int64, idle float64, now time.Time) *upsColdWarn {
	var model any // _model_id(model)
	if s, isStr := modelRaw.(string); isStr && upsColdModelRe.MatchString(s) {
		model = s
	}
	ttl := upsKeepwarmTTL(usage)
	w := &upsColdWarn{e: e, dir: dir, marker: marker, gapKey: gapKey, told: float64(now.UnixNano()) / 1e9}
	w.text = e.upsColdTexts(context, model, idle, ttl)
	sum := sha256.Sum256([]byte(projectDir))
	w.stateJSON = `{"gap_key":` + pyDumps(gapKey, true, false) + `,"told_at":` + pyFloatStr(w.told) +
		`,"kind":"warn","context":` + strconv.FormatInt(context, 10) + `,"model":` + pyDumps(model, true, false) +
		`,"ttl":"` + ttl + `","session_id":` + pyDumps(sid, true, false) + `,"project_id":"` + hex.EncodeToString(sum[:]) + `"}`
	// The event's detail goes through credential_patterns: custom patterns, or a
	// status file this port cannot write exactly, are Python's.
	if customRedactionInPlay() || !ptRedactStatusSure() {
		ptQFail("custom redaction or an unwritable redaction status: " + ptRedactStatusWhy())
	}
	w.event = e.planCompressionEvent(ptQCompressionEvent{feature: "cold_guard", sessionID: sid, detail: "warn", tier: "estimated"})
	return w
}

// publish is _publish: the decision is rechecked while it is committed so
// racing hooks tell only once. false = pass.
func (w *upsColdWarn) publish() bool {
	lease := newPtLease(filepath.Join(w.dir, ".markers.lease"), 0.025, true)
	lease.reclaimReleased = true
	if !lease.acquire() {
		return false
	}
	defer lease.release()
	cur := ptQReadJSON(w.marker, false)
	switch cur.state {
	case ptQFileMissing:
	case ptQFileOK:
		o, isO := cur.v.(pyObj)
		if !isO {
			return false
		}
		if gk, isS := ptQGet(o, "gap_key", nil).(string); isS && gk == w.gapKey {
			return false
		}
		if n, isNum := ptQGet(o, "told_at", nil).(json.Number); isNum && pyFloatOf(n) > w.told {
			return false
		}
		if upsColdHasBlocks(o) {
			return false // ask-mode history appeared since the plan: left to the next prompt
		}
	default:
		return false
	}
	tmp, err := os.CreateTemp(w.dir, ".marker-")
	if err != nil {
		return false
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.WriteString(w.stateJSON); err != nil {
		tmp.Close()
		return false
	}
	_ = tmp.Sync()
	if err := tmp.Close(); err != nil {
		return false
	}
	return os.Rename(name, w.marker) == nil
}

// run publishes the marker, logs the compression event and returns the
// systemMessage line ("" when another hook told first).
func (w *upsColdWarn) run(r *ptRun) string {
	if w == nil {
		return ""
	}
	if err := os.MkdirAll(w.dir, 0o700); err != nil {
		return ""
	}
	if !w.publish() {
		return ""
	}
	r.redactStatus() // _log_compression_event's first redaction writes the status file
	w.e.runCompressionEvent(w.event)
	return pyDumps(pyObj{{"systemMessage", w.text}}, true, false) + "\n"
}
