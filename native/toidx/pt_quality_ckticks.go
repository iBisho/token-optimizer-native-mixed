package main

// pt_quality_ckticks.go: the checkpoint decisions at the end of
// quality_cache (quality_archive.py 5576-5590): _maybe_progressive_checkpoint,
// _maybe_checkpoint_on_quality_or_milestone, _checkpoint_cooldown_remaining and
// _record_checkpoint_metadata (slice B4f of posttool-spec.md section 13).
//
// tickCheckpoints is one function for both phases. Dry (the plan) simulates
// the cache file in memory and builds each checkpoint without writing, so
// whatever hands off does so before the tick writes anything; exec (the run)
// takes the same decisions and does the writes.
//
// Dry assumes every checkpoint write works; exec takes each decision from the
// live result, as Python does, so a failed write behaves as it does there.

import (
	"slices"
	"strconv"
	"time"
)

var ptQProgressiveBands = []int64{20, 35, 50, 65, 80}
var ptQQualityCheckpointThresholds = []int64{80, 70, 50, 40}

// progressiveEnabled is _PROGRESSIVE_ENABLED.
func (e *ptQEnv) progressiveEnabled() bool {
	v, set := e.env("TOKEN_OPTIMIZER_PROGRESSIVE_CHECKPOINTS")
	return !set || (v != "0" && v != "false" && v != "no" && v != "off")
}

func ptQEpoch(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

// cooldownRemaining is _checkpoint_cooldown_remaining(result).
func (e *ptQEnv) cooldownRemaining(result pyObj, now time.Time) int64 {
	cd := e.intEnv("TOKEN_OPTIMIZER_CHECKPOINT_COOLDOWN_SECONDS", 90)
	last := ptQGet(result, "last_checkpoint_epoch", nil)
	if !ptQTruthy(last) {
		return 0
	}
	n, ok := ptQNumOf(last)
	if !ok {
		return 0 // TypeError
	}
	v := pySubN(pyAddN(n, pyI(cd)), pyFl(ptQEpoch(now)))
	f := v.float()
	if f != f {
		return 0 // ValueError
	}
	if f-f != 0 {
		ptQFail("int() of an infinite cooldown (OverflowError is not caught)")
	}
	r := ptQIntTrunc(v)
	return max(0, r)
}

// tickCheckpoints is the tail of quality_cache for result (the dict as the
// last statement before the progressive checkpoint left it) and written (the
// quality cache file's content at that point).
func (e *ptQEnv) tickCheckpoints(p *ptQCachePlan, result, written pyObj, dry bool) {
	result = ptQDeepCopy(result).(pyObj)
	cur := ptQDeepCopy(written).(pyObj)
	now := func() time.Time {
		if dry {
			return e.now
		}
		return time.Now()
	}
	set := func(k string, v any) { result = pyObjSet(result, k, v) }
	write := func() {
		if dry {
			cur = ptQDeepCopy(result).(pyObj)
			return
		}
		ptQWriteQualityCache(e.cacheDir, p.cachePath, p.markerPath, result)
	}
	record := func(trigger, cpPath string, fill, score any) {
		set("last_checkpoint_epoch", int64(ptQEpoch(now())))
		set("last_checkpoint_trigger", trigger)
		set("last_checkpoint_path", cpPath)
		if fill != nil {
			set("last_checkpoint_fill_pct", pyRoundN(ptQMustNum(fill), 1).value())
		}
		if score != nil {
			set("last_checkpoint_quality_score", pyRoundN(ptQMustNum(score), 1).value())
		}
		write()
	}
	sid := ptQStemOf(p.filepath)
	capture := func(trigger string, fill, score any) string {
		return e.compactCapture(ptQCaptureArgs{transcript: p.filepath, sessionID: sid, trigger: trigger,
			fillPct: fill, qualityScore: score, cache: cur}, dry)
	}
	listOf := func(key string) []any {
		v := ptQGet(result, key, []any{})
		l, ok := v.([]any)
		if !ok {
			ptQFail(key + " that is not a list")
		}
		return l
	}

	// Progressive checkpoints (v3.0)
	if e.progressiveEnabled() && pyGT(ptQMustNum(ptQGet(result, "fill_pct", int64(0))), pyI(0)) {
		fill := ptQGet(result, "fill_pct", nil)
		fillN := ptQMustNum(fill)
		if p.filepath != "" && !pyLE(fillN, pyI(0)) {
			captured := listOf("progressive_bands_captured")
			if e.cooldownRemaining(result, now()) <= 0 {
				target := int64(-1)
				for i := len(ptQProgressiveBands) - 1; i >= 0; i-- {
					band := ptQProgressiveBands[i]
					if pyGE(fillN, pyI(band)) && !ptQListHasInt(captured, band) {
						target = band
						break
					}
				}
				if target >= 0 {
					t0 := now()
					trigger := "progressive-" + strconv.FormatInt(target, 10)
					cp := capture(trigger, fill, nil)
					elapsed := int64(0)
					if !dry {
						elapsed = int64(now().Sub(t0).Seconds() * 1000)
					}
					if cp != "" {
						bands := append([]any(nil), captured...)
						for _, band := range ptQProgressiveBands {
							if band <= target && !ptQListHasInt(bands, band) {
								bands = append(bands, band)
							}
						}
						slices.SortStableFunc(bands, func(a, b any) int {
							x, y := ptQMustNum(a), ptQMustNum(b)
							switch {
							case pyLT(x, y):
								return -1
							case pyLT(y, x):
								return 1
							}
							return 0
						})
						set("progressive_bands_captured", bands)
						set("progressive_last_checkpoint", cp)
						set("progressive_capture_ms", elapsed)
						record(trigger, cp, fill, ptQGet(result, "score", nil))
					}
				}
			}
		}
	}

	// Quality thresholds and edit-batch milestones.
	if p.filepath == "" {
		return
	}
	score := ptQGet(result, "score", nil)
	fill := ptQGet(result, "fill_pct", nil)
	cooldown := e.cooldownRemaining(result, now())
	qualityCaptured := listOf("quality_thresholds_captured")
	if score != nil && cooldown <= 0 {
		sn := ptQMustNum(score)
		for _, th := range ptQQualityCheckpointThresholds {
			if pyLT(sn, pyI(th)) && !ptQListHasInt(qualityCaptured, th) {
				trigger := "quality-" + strconv.FormatInt(th, 10)
				cp := capture(trigger, fill, score)
				if cp != "" {
					qc := append(append([]any(nil), qualityCaptured...), th)
					slices.SortStableFunc(qc, func(a, b any) int {
						x, y := ptQMustNum(a), ptQMustNum(b)
						switch {
						case pyLT(y, x):
							return -1
						case pyLT(x, y):
							return 1
						}
						return 0
					})
					set("quality_thresholds_captured", qc)
					record(trigger, cp, fill, score)
					return
				}
				break
			}
		}
	}

	writes := int64(len(p.qd.Writes))
	files := map[string]bool{}
	for _, w := range p.qd.Writes {
		if w.Path != "" {
			files[w.Path] = true
		}
	}
	unique := int64(len(files))
	marker, ok := ptQGet(result, "edit_batch_marker", pyObj{}).(pyObj)
	if !ok {
		ptQFail("edit_batch_marker that is not a dict")
	}
	markerWrites, ok1 := ptQIntOrZero(ptQGet(marker, "write_count", int64(0)))
	markerFiles, ok2 := ptQIntOrZero(ptQGet(marker, "unique_file_count", int64(0)))
	if !ok1 || !ok2 {
		ptQFail("edit_batch_marker with a non-integer count")
	}
	writeDelta, fileDelta := writes-markerWrites, unique-markerFiles
	if cooldown <= 0 && (writeDelta >= e.intEnv("TOKEN_OPTIMIZER_EDIT_BATCH_WRITE_THRESHOLD", 4) ||
		fileDelta >= e.intEnv("TOKEN_OPTIMIZER_EDIT_BATCH_FILE_THRESHOLD", 3)) {
		trigger := "milestone-edit-batch"
		cp := capture(trigger, fill, score)
		if cp != "" {
			stats := pyObj{{"write_count", writes}, {"unique_file_count", unique}}
			set("edit_batch_marker", stats)
			log := append([]any(nil), listOf("milestone_history")...)
			log = append(log, pyObj{{"trigger", trigger}, {"write_count", writes}, {"unique_file_count", unique},
				{"timestamp", ptQUTCISO(now())}})
			if len(log) > 10 {
				log = log[len(log)-10:]
			}
			set("milestone_history", log)
			record(trigger, cp, fill, score)
		}
	}
}
