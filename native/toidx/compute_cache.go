package main

// Result cache for "toidx compute". A dashboard regen sends every transcript
// of its window each time, and a job's result depends only on the job line,
// this binary and the parts of the context file the job read. Each ok result
// is stored as
//
//	<cache>/compute/v<formatVersion>/<key>.<size>.<mtime_ns>.json
//
// and served again while the source still has that size and mtime, the same
// rule as the projections. The file holds one line of dependencies, then the
// result JSON.
//
// key = sha256(binary, kind base, job line), where the kind base is what a
// kind reads from the context file as a whole: nothing for "counted" and
// "product", the format version for "turns", the version and the installed
// skills for "session". The price cards and the time-zone table are not in
// the key: they change between runs (Python adds every new model string to
// the context file, and moves the table's end once a day), and keying on
// them made each such change re-run every job. Instead the entry records the
// cards it priced with (model -> card digest) and, for "session", the table
// entries covering the seconds it converted; it is served only while the
// current context gives the same cards and the same entries over that range.
// Results that are not "ok" are never stored. Entries unused for 3 days are
// removed.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

var (
	computeCacheDir string // "" = cache off
	computeBinHash  []byte
)

const computeCacheTTL = 72 * time.Hour

// computeCacheFormat changes when the key or the entry layout does.
const computeCacheFormat = "2"

func initComputeCache(cacheDir string) {
	if os.Getenv("TOIDX_COMPUTE_CACHE") == "0" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		return
	}
	dir := filepath.Join(cacheDir, "compute", fmt.Sprintf("v%d", formatVersion))
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	eh := sha256.Sum256(bin)
	computeBinHash = eh[:]
	computeCacheDir = dir
	pruneComputeCache(dir, time.Now().Add(-computeCacheTTL))
}

// prepare fills the context's derived lookups: installed skill names,
// card digests and the per-kind key bases.
func (c *computeCtx) prepare() {
	c.installed = map[string]bool{}
	for _, n := range c.Skills.Names {
		c.installed[n] = true
	}
	c.cardHash = make(map[string]string, len(c.Models))
	for m, card := range c.Models {
		b, err := json.Marshal(card)
		if err != nil {
			continue // never matches: entries priced with it are not served
		}
		sum := sha256.Sum256(b)
		c.cardHash[m] = hex.EncodeToString(sum[:16])
	}
	skills, _ := json.Marshal(c.Skills)
	c.keyBase = map[string][]byte{
		"turns":   []byte(fmt.Sprintf("v=%d", c.V)),
		"session": append([]byte(fmt.Sprintf("v=%d\x00", c.V)), skills...),
	}
}

func computeCacheKey(c *computeCtx, j computeJob) string {
	h := sha256.New()
	h.Write(computeBinHash)
	h.Write([]byte(computeCacheFormat))
	h.Write([]byte{0})
	if c != nil {
		h.Write(c.keyBase[j.kind])
	}
	h.Write([]byte{0})
	for _, s := range []string{j.kind, j.src, j.reason, j.ws, j.we} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func computeCachePath(key string, size, mtime int64) string {
	return filepath.Join(computeCacheDir, fmt.Sprintf("%s.%d.%d.json", key, size, mtime))
}

// ---- dependencies --------------------------------------------------------------

// computeDeps is what a job read from the price cards and the time-zone
// table (jobState records it while the job runs).
type computeDeps struct {
	cards      map[string]bool
	tzLo, tzHi int64
	tzSet      bool
}

func (d *computeDeps) noteCard(model string) {
	if d.cards == nil {
		d.cards = map[string]bool{}
	}
	d.cards[model] = true
}

func (d *computeDeps) noteSecond(sec int64) {
	if !d.tzSet {
		d.tzLo, d.tzHi, d.tzSet = sec, sec, true
		return
	}
	d.tzLo, d.tzHi = min(d.tzLo, sec), max(d.tzHi, sec)
}

type depsTZ struct {
	Lo int64      `json:"lo"`
	Hi int64      `json:"hi"`
	E  [][2]int64 `json:"e"`
}

type depsRecord struct {
	M  [][2]string `json:"m"`
	TZ *depsTZ     `json:"tz"`
}

// tzRange is the table entries offsetAt can return for a second in [lo, hi],
// or ok=false when part of the range is outside the table.
func (c *computeCtx) tzRange(lo, hi int64) ([][2]int64, bool) {
	if len(c.TZ) == 0 || lo > hi || lo < c.TZ[0][0] || hi >= c.TZMax {
		return nil, false
	}
	i := sort.Search(len(c.TZ), func(i int) bool { return c.TZ[i][0] > lo }) - 1
	k := sort.Search(len(c.TZ), func(i int) bool { return c.TZ[i][0] > hi }) - 1
	return c.TZ[i : k+1], true
}

func encodeDeps(c *computeCtx, d *computeDeps) ([]byte, bool) {
	rec := depsRecord{M: [][2]string{}}
	if d != nil {
		names := make([]string, 0, len(d.cards))
		for m := range d.cards {
			names = append(names, m)
		}
		sort.Strings(names)
		for _, m := range names {
			h, ok := c.cardHash[m]
			if !ok {
				return nil, false
			}
			rec.M = append(rec.M, [2]string{m, h})
		}
		if d.tzSet {
			e, ok := c.tzRange(d.tzLo, d.tzHi)
			if !ok {
				return nil, false
			}
			rec.TZ = &depsTZ{d.tzLo, d.tzHi, e}
		}
	}
	b, err := json.Marshal(rec)
	return b, err == nil
}

// depsHold: the current context gives what the stored entry was built with.
func depsHold(c *computeCtx, b []byte) bool {
	var rec depsRecord
	if json.Unmarshal(b, &rec) != nil {
		return false
	}
	if len(rec.M) > 0 && c == nil {
		return false
	}
	for _, mh := range rec.M {
		if h, ok := c.cardHash[mh[0]]; !ok || h != mh[1] {
			return false
		}
	}
	if rec.TZ != nil {
		if c == nil {
			return false
		}
		e, ok := c.tzRange(rec.TZ.Lo, rec.TZ.Hi)
		if !ok || len(e) != len(rec.TZ.E) {
			return false
		}
		for i := range e {
			if e[i] != rec.TZ.E[i] {
				return false
			}
		}
	}
	return true
}

// ---- entries ---------------------------------------------------------------------

func cachedResult(c *computeCtx, j computeJob, size, mtime int64) ([]byte, bool) {
	if computeCacheDir == "" {
		return nil, false
	}
	p := computeCachePath(computeCacheKey(c, j), size, mtime)
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	deps, result, found := bytes.Cut(b, []byte{'\n'})
	if !found || !depsHold(c, deps) || !validJSON(result) {
		return nil, false
	}
	// Keep entries in use from being pruned.
	if st, err := os.Stat(p); err == nil && time.Since(st.ModTime()) > 24*time.Hour {
		now := time.Now()
		os.Chtimes(p, now, now)
	}
	return result, true
}

// storeResult keeps an ok result; d is what the job read from the context
// (nil for kinds that read none of it).
func storeResult(c *computeCtx, j computeJob, d *computeDeps, size, mtime int64, result []byte) {
	if computeCacheDir == "" || !validJSON(result) {
		return
	}
	deps, ok := encodeDeps(c, d)
	if !ok {
		return
	}
	key := computeCacheKey(c, j)
	tmp, err := os.CreateTemp(computeCacheDir, key+".*.tmp")
	if err != nil {
		return
	}
	_, werr := tmp.Write(append(append(deps, '\n'), result...))
	cerr := tmp.Close()
	dst := computeCachePath(key, size, mtime)
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), dst) != nil {
		os.Remove(tmp.Name())
		return
	}
	// Drop results of older versions of the same transcript.
	if old, err := filepath.Glob(filepath.Join(computeCacheDir, key+".*.json")); err == nil {
		for _, o := range old {
			if o != dst {
				os.Remove(o)
			}
		}
	}
}

func pruneComputeCache(dir string, cutoff time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
