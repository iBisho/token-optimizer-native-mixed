package main

// prr_shadow.go: read_cache._first_read_compress for the shadow cohorts, the
// part that runs for a first whole-file read of a structure-supported file of
// 16 KiB to 2 MiB: summarize it, and when the structure map would save at least
// 40% of the tokens, write the measurement the cohort edit-rate is computed
// from (an edit-rate marker in the session store, an opportunity row in
// trends.db, a control row in diagnostics/periphery_exposures.jsonl and a
// tool_outputs row) while the file itself is served in full. Cohorts that are
// promoted to active serve a skeleton or periphery maps instead; those, and
// every file this port cannot summarize without a parser, stay in Python.

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"
)

// prrActiveCohorts is FIRST_READ_ACTIVE_COHORTS.
var prrActiveCohorts = map[[2]string]bool{
	{"python", "16-64KB"}: true, {"python", "64-256KB"}: true,
	{"typescript", "16-64KB"}: true, {"typescript", "64-256KB"}: true,
}

// prrStrictCap is STRICT_CONTEXT_CAPS.get(type, len(text)).
func prrStrictCap(s *prrSummary) int {
	switch s.replacementType {
	case "signatures":
		return 350
	case "top_level":
		return 500
	case "skeleton":
		return 850
	case "digest":
		return 500
	}
	return pyStrLen(s.text)
}

// prrSizeBand is _first_read_size_band.
func prrSizeBand(n int64) string {
	kb := float64(n) / 1024
	switch {
	case kb < 16:
		return "<16KB"
	case kb < 64:
		return "16-64KB"
	case kb < 256:
		return "64-256KB"
	case kb < 1024:
		return "256KB-1MB"
	}
	return "1-2MB"
}

// prrShadow is what the shadow measurement writes.
type prrShadow struct {
	markerKey  string
	marker     pyObj // the stored JSON, without its timestamp
	event      ptCompressionEvent
	language   string
	band       string
	toolOutput []any // the 15 values of the spooled tool_outputs row, timestamp at [8]
}

func prrHexSHA(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// prrPlanShadow plans _first_read_compress for a whole-file first read. content
// is the text read_cache already holds (nil: the file is read afresh). false =
// hand off.
func prrPlanShadow(job *prrJob, content *string, filePath, language string, size int64, toolUseID string) bool {
	var text string
	if content != nil {
		text = *content
	} else {
		fc, _, ok := ptTextRead(filePath)
		if !ok {
			prrHandOff("read")
			return false
		}
		text = fc
	}
	result, ok := prrSummarize(filePath, text, 0, 0, ptEstimateTokens(text), size)
	if !ok {
		prrHandOff("first_read_structure")
		return false
	}
	if !result.eligible {
		return true
	}
	orig := result.fileTokens
	if orig == 0 {
		orig = ptEstimateTokens(text)
	}
	skel := result.tokens
	if orig <= 0 {
		return true
	}
	ratio := 1.0 - float64(skel)/float64(orig)
	if ratio < 0.40 {
		return true
	}
	band := prrSizeBand(size)
	if prrActiveCohorts[[2]string{language, band}] {
		prrHandOff("first_read_active")
		return false
	}
	if !prrNeedRedaction(job) || !ptCompressionLogSure() {
		prrHandOff("redact")
		return false
	}
	safePath, ok1 := redactCredentials(filePath, false)
	safeSkel, ok2 := redactCredentials(result.text, false)
	if !ok1 || !ok2 {
		prrHandOff("redact")
		return false
	}
	if _, ok := redactCredentials(language, false); !ok {
		prrHandOff("redact")
		return false
	}
	roundedRatio := pyRoundN(pyFl(ratio), 4).value()
	sh := &prrShadow{
		markerKey: "shadow_fr:" + safePath,
		marker:    pyObj{{"lang", language}, {"band", band}, {"ratio", roundedRatio}, {"resolved", int64(0)}},
		event: ptCompressionEvent{feature: "first_read_skeleton", sessionID: job.sid, commandPattern: language, tier: "opportunity",
			detail: "shadow size_bytes=" + strconv.FormatInt(size, 10), originalTokens: orig, compressedTokens: skel, qualityPreserved: true},
		language: language, band: band,
	}
	cutPath := prrRuneHead(safePath, 500)
	id := "fr_shadow_" + prrHexSHA(job.sid + "|" + filePath)[:16]
	hash := prrHexSHA(prrRuneHead(result.text, 10000))[:16]
	index, idxTrunc := ptBoundIndex(safeSkel)
	sh.toolOutput = []any{id, "Read", "read", cutPath, hash, int64(pyStrLen(result.text)), skel, prrRuneHead(safeSkel, 1500),
		float64(0), cutPath, language, "first_read_skeleton", index, nil, idxTrunc}
	job.shadow = sh
	job.toolUseID = toolUseID
	return true
}

// prrRecordControl is _measure.periphery_exposure.record_control for one path.
func prrRecordControl(snap, sessionID, toolUseID, path, language, band string) {
	if sessionID == "" || toolUseID == "" {
		return
	}
	compact := func(items ...string) string {
		parts := make([]string, len(items))
		for i, it := range items {
			parts[i] = pyDumps(it, true, false)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	str := func(s string) string { return pyDumps(s, true, false) }
	row := `{"exposure_id":` + str(prrHexSHA(compact(sessionID, toolUseID, path, "no_map"))) +
		`,"session_id":` + str(prrHexSHA(sessionID)) +
		`,"tool_use_id":` + str(prrHexSHA(toolUseID)) +
		`,"path_id":` + str(prrHexSHA(compact(sessionID, path))) +
		`,"language":` + str(language) + `,"band":` + str(band) +
		`,"timestamp":` + pyRepr(ptNow()) + `,"arm":"no_map","read_confirmed":false}`
	dir := filepath.Join(snap, "diagnostics")
	if err := pyMkdir(dir, 0o700); err != nil {
		return
	}
	_ = prrAppendLine(filepath.Join(dir, "periphery_exposures.jsonl"), row)
}

// run writes the shadow measurement in Python's order.
func (sh *prrShadow) run(j *prrJob, s *ptStore, db *pyDB) {
	marker := append(pyObj{{"ts", ptNow()}}, sh.marker...)
	if _, err := db.exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", sh.markerKey, pyDumps(marker, true, false)); err != nil {
		_ = db.rollback()
		return
	}
	if err := db.commit(); err != nil {
		_ = db.rollback()
		return
	}
	ptLogCompressionEvent(j.snap, sh.event)
	prrRecordControl(j.snap, j.sid, j.toolUseID, j.filePath, sh.language, sh.band)
	sh.toolOutput[8] = ptNow()
	_ = s.enqueue(pyObj{{"kind", "tool_output"}, {"values", sh.toolOutput}})
}
