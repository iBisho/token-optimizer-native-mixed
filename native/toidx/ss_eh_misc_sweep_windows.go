//go:build windows

package main

// ss_eh_misc_sweep_windows.go: quality_archive.maybe_sweep_stale_leases()
// (the once-a-day stale-lease sweeper of ensure-health) with
// hook_runtime._sweep_stale_leases / _sweep_qlease_is_stale /
// _sweep_mtime_is_stale and lease_candidate_cleanup.sweep / owner_is_gone.

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	ssSweepThrottleS   = 86400 // _QLEASE_SWEEP_THROTTLE_SECONDS
	ssSweepLeaseGrace  = 3600  // _SWEEP_LEASE_EXPIRED_GRACE
	ssSweepMtimeAge    = 86400 // _SWEEP_MTIME_AGE / lease_candidate_cleanup._AGE
	ssSweepMaxFiles    = 2000
	ssSweepMarkerName  = ".qlease-sweep-throttle" // _QLEASE_SWEEP_MARKER
	ssSweepCandReadCap = 4096
)

var ssSweepCandidateRe = regexp.MustCompile(`^\.\.(?:archive-cleanup\.lease|cohort_tripwire\.lock\.lease)\.candidate-[0-9a-f]{32}$`)

// ssMiscOwnerIsGone is lease_candidate_cleanup.owner_is_gone (tests replace it).
var ssMiscOwnerIsGone = ssWinOwnerIsGone

// ssEHSweepLeases is maybe_sweep_stale_leases(): at most once a day, sweep
// the quality-cache dir's dead lease artifacts and the data dir's orphaned
// lease candidates, then stamp the throttle marker.
func ssEHSweepLeases(c *ssCtx) {
	marker := filepath.Join(c.env.cacheDir, ssSweepMarkerName)
	if st, err := os.Stat(marker); err == nil && ssMiscNowS()-ssMiscMtime(st) < ssSweepThrottleS {
		return
	}
	ssSweepStaleLeases(c.env.cacheDir, ssMiscNowS())
	ssSweepLeaseCandidates(c.snap, ssMiscNowS())
	if os.MkdirAll(filepath.Dir(marker), 0o777) == nil {
		_ = ssMiscTouch(marker)
	}
}

// ssSweepStaleLeases is hook_runtime._sweep_stale_leases(directory, now).
func ssSweepStaleLeases(dir string, now float64) int {
	removed := 0
	if !isDirFollow(dir) {
		return 0
	}
	leaseCutoff := now - ssSweepLeaseGrace
	mtimeCutoff := now - ssSweepMtimeAge
	entries, err := ptReadDirUnsorted(dir)
	if err != nil {
		return 0
	}
	for seen, e := range entries {
		if seen >= ssSweepMaxFiles {
			break
		}
		name := e.Name()
		if name == "" || e.IsDir() {
			continue
		}
		mtimeStale := func() bool {
			info, err := e.Info()
			return err == nil && ssMiscMtime(info) < mtimeCutoff
		}
		remove := false
		switch {
		case strings.HasSuffix(name, ".qlease"):
			stale, abort := ssSweepQleaseIsStale(filepath.Join(dir, name), leaseCutoff, mtimeStale)
			if abort {
				return removed // an AttributeError reaches the outer except
			}
			remove = stale
		case strings.HasPrefix(name, ".") && (strings.Contains(name, ".candidate-") || strings.Contains(name, ".reclaim-")):
			remove = mtimeStale()
		case strings.HasSuffix(name, ".qlock"):
			remove = mtimeStale()
		}
		if remove && os.Remove(filepath.Join(dir, name)) == nil {
			removed++
		}
	}
	return removed
}

// ssSweepQleaseIsStale is _sweep_qlease_is_stale: (remove, abort the scan).
func ssSweepQleaseIsStale(path string, leaseCutoff float64, mtimeStale func() bool) (bool, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return mtimeStale(), false
	}
	raw = bytes3TrimBOM(raw)
	if len(raw) >= 4 && (raw[0] == 0 || raw[1] == 0 || raw[2] == 0 || raw[3] == 0) {
		ptQFail("qlease in a UTF-16/32 encoding")
	}
	if !utf8.Valid(raw) {
		if bytes.IndexByte(raw, 0xED) >= 0 {
			ptQFail("qlease that may hold surrogatepass bytes")
		}
		return mtimeStale(), false // UnicodeDecodeError is a ValueError: mtime gate
	}
	v, err := pyJSONLoads(string(raw))
	if err == errPyJSONUnsure {
		ptQFail("qlease JSON this port cannot judge")
	}
	if err != nil {
		return mtimeStale(), false
	}
	owner, ok := v.(pyObj)
	if !ok {
		return false, true // owner.get: AttributeError
	}
	expires, _ := pyObjGet(owner, "expires_wall")
	if n, isNum := ptQNumOf(expires); isNum && ssNumPositive(n) {
		return n.float() < leaseCutoff, false
	}
	return mtimeStale(), false
}

// ssNumPositive is `x > 0` for an int / float.
func ssNumPositive(n pyNum) bool {
	if n.isF {
		return n.f > 0
	}
	return n.i > 0
}

func bytes3TrimBOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b[3:]
	}
	return b
}

// ssSweepLeaseCandidates is lease_candidate_cleanup.sweep(directory, now).
func ssSweepLeaseCandidates(dir string, now float64) int {
	cutoff := now - ssSweepMtimeAge
	removed := 0
	entries, err := ptReadDirUnsorted(dir)
	if err != nil {
		return 0
	}
	for index, e := range entries {
		if index >= ssSweepMaxFiles {
			break
		}
		if !ssSweepCandidateRe.MatchString(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		// entry.stat(follow_symlinks=False): on Windows the scandir data,
		// cached on the entry. The re-check before the unlink reads that same
		// cache, so it always passes there; the port keeps it a no-op too.
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || ssMiscMtime(info) >= cutoff {
			continue
		}
		if pid, ok := ssSweepCandidatePid(path); !ok {
			continue // open() raised OSError
		} else if pid > 0 && !ssMiscOwnerIsGone(pid) {
			continue
		}
		if os.Remove(path) == nil {
			removed++
		}
	}
	return removed
}

// ssSweepCandidatePid is the owner pid of a candidate file: (pid, opened).
// A file that does not parse (ValueError / TypeError / AttributeError)
// answers pid 0: the candidate is reaped.
func ssSweepCandidatePid(path string) (int64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	if !utf8.Valid(raw) {
		if len(raw) > ssSweepCandReadCap {
			ptQFail("lease candidate with bad UTF-8 past its 4096-char read")
		}
		return 0, true // UnicodeDecodeError (ValueError): reaped
	}
	// f.read(4096) in text mode: the first 4096 characters after newline
	// translation.
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	if n := 0; len(text) > ssSweepCandReadCap {
		for i := range text {
			if n == ssSweepCandReadCap {
				text = text[:i]
				break
			}
			n++
		}
	}
	v, err := pyJSONLoads(text)
	if err == errPyJSONUnsure {
		ptQFail("lease candidate JSON this port cannot judge")
	}
	if err != nil {
		return 0, true
	}
	owner, ok := v.(pyObj)
	if !ok {
		return 0, true
	}
	p, has := pyObjGet(owner, "pid")
	if !has {
		return 0, true
	}
	switch x := p.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				ptQFail("lease candidate pid outside int64")
			}
			return n, true
		}
		return ssSweepIntOfFloat(pyFloatOf(x)), true
	case float64:
		return ssSweepIntOfFloat(x), true
	case string:
		n, valid, sure := pyIntStr(x)
		if !sure {
			ptQFail("int() of an unusual pid str")
		}
		if !valid {
			return 0, true
		}
		return n, true
	}
	return 0, true // None / containers: TypeError
}

func ssSweepIntOfFloat(f float64) int64 {
	if math.IsNaN(f) {
		return 0 // ValueError: reaped
	}
	if math.IsInf(f, 0) {
		ptQFail("int() of an infinite pid") // OverflowError escapes the sweep
	}
	return pyTruncInt(f)
}
