package main

// ups_boot.go: the quality-cache bootstrap of the UserPromptSubmit runner.
//
// The runner's `quality-cache --warn` call finds no cache file for the
// session (SessionStart normally creates it; a timed-out one leaves none) and
// goes through quality_cache's bootstrap: the 2 s lease
// (TOKEN_OPTIMIZER_QUALITY_BOOTSTRAP_LOCK_TIMEOUT), the double-checked read of
// a cache another process wrote meanwhile, then the same compute, write,
// messages, warn and checkpoints as a refresh (ups_quality.go).
//
// After the three always-on subcommands a non-harness run asks
// `_quality_cache_is_missing`; when the cache is STILL missing (the lease was
// busy for 2 s, or the write failed) the runner runs `quality-cache --force`
// once more (`_sub_quality_cache_force`): the same bootstrap with force=True
// and warn=False, gated by the quality-cache-force once-per-session marker,
// which is written only when that run produced a score. The pieces are the
// PostCompact refresh's (pc_post.go: pcPost with post=false).
//
// A transcript that does not resolve is not a bootstrap: quality_cache returns
// None before it computes anything, and so does the recovery run.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// upsBoot is the planned recovery run.
type upsBoot struct {
	run    *pcPost
	marker string // the quality-cache-force once-per-session marker ("" = none)
}

// planBootRetry plans `_sub_quality_cache_force` for the case that the first
// attempt left the cache missing. The run reuses the first attempt's plan: a
// bootstrap has no previous cache, so both attempts compute the same result.
func (t *upsTick) planBootRetry(in map[string]any) {
	e := t.e
	marker := ""
	switch v := in["session_id"].(type) {
	case string:
		if m, ok := e.onceMarker("quality-cache-force", v); ok {
			marker = m
		}
	case nil:
	default:
		if pyTruthy(v) {
			ptQFail("session_id of an unusual type")
		}
	}
	if marker != "" && ptQExists(marker) {
		return // the recovery run returns at its marker check
	}
	f := &pcPost{e: e, plan: t.plan, bootstrap: true, msgs: t.msgs}
	f.planFollow()
	e.tickCheckpoints(t.plan, f.finalResult, f.finalWrite, true) // a capture this port cannot build hands off now
	t.retry = &upsBoot{run: f, marker: marker}
}

// lockLease takes the lease of the --warn call: the 2 s bootstrap lease when
// the cache is missing, the short refresh lease otherwise.
func (t *upsTick) lockLease(remaining func() float64, stderr *strings.Builder) *ptLease {
	if !t.bootstrap {
		return t.plan.lock(t.e, remaining, func(s string) { stderr.WriteString(s) })
	}
	return (&pcPost{e: t.e, plan: t.plan, bootstrap: true}).lock(remaining, stderr)
}

// cacheWrittenByOther is quality_cache's double-checked read: a bootstrap that
// waited for the lease finds the cache another process just wrote.
func (t *upsTick) cacheWrittenByOther() bool {
	p := t.plan
	return ptQExists(p.cachePath) && len(ptQReadQualityCache(p.cachePath)) > 0
}

// runBootRetry is the runner's recovery branch: only when the cache is still
// missing after the --warn call.
func (t *upsTick) runBootRetry(r *ptRun, stderr *strings.Builder) string {
	b := t.retry
	if b == nil || t.plan == nil || ptQExists(t.plan.cachePath) {
		return ""
	}
	p := t.plan
	var out, diag strings.Builder
	b.run.run(r, &out, &diag)
	if diag.Len() > 0 {
		stderr.WriteString("--- quality-cache --force (bootstrap) ---\n" + diag.String())
	}
	// `score is not None`: this run wrote the cache (its timestamp is in it).
	if b.marker != "" && ptQExists(p.cachePath) {
		got := ptQGet(ptQReadQualityCache(p.cachePath), "timestamp", nil)
		if got != nil && got == ptQGet(p.result, "timestamp", nil) {
			if os.MkdirAll(filepath.Dir(b.marker), 0o777) == nil {
				_ = os.WriteFile(b.marker, []byte(`{"ts": `+itoa64(time.Now().UnixMilli())+`}`), 0o666)
			}
		}
	}
	return out.String()
}
