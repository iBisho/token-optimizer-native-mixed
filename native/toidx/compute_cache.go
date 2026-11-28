package main

// Result cache for "toidx compute". A dashboard regen sends every transcript
// of its window each time, and a job's result depends only on the job line,
// the context file (prices, skills, time-zone table) and this binary. Each
// ok result is stored as
//
//	<cache>/compute/v<formatVersion>/<key>.<size>.<mtime_ns>.json
//
// and served again while the source still has that size and mtime, the same
// rule as the projections. key = sha256(binary, context, job line). Results
// that are not "ok" are never stored. Entries unused for 3 days are removed.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

var (
	computeCacheDir string // "" = cache off
	computeKeyBase  []byte
)

const computeCacheTTL = 72 * time.Hour

func initComputeCache(cacheDir string, ctxData []byte) {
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
	eh, ch := sha256.Sum256(bin), sha256.Sum256(ctxData)
	computeKeyBase = append(eh[:], ch[:]...)
	computeCacheDir = dir
	pruneComputeCache(dir, time.Now().Add(-computeCacheTTL))
}

func computeCacheKey(j computeJob) string {
	h := sha256.New()
	h.Write(computeKeyBase)
	for _, s := range []string{j.kind, j.src, j.reason, j.ws, j.we} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func computeCachePath(key string, size, mtime int64) string {
	return filepath.Join(computeCacheDir, fmt.Sprintf("%s.%d.%d.json", key, size, mtime))
}

func cachedResult(j computeJob, size, mtime int64) ([]byte, bool) {
	if computeCacheDir == "" {
		return nil, false
	}
	p := computeCachePath(computeCacheKey(j), size, mtime)
	b, err := os.ReadFile(p)
	if err != nil || !validJSON(b) {
		return nil, false
	}
	// Keep entries in use from being pruned.
	if st, err := os.Stat(p); err == nil && time.Since(st.ModTime()) > 24*time.Hour {
		now := time.Now()
		os.Chtimes(p, now, now)
	}
	return b, true
}

func storeResult(j computeJob, size, mtime int64, result []byte) {
	if computeCacheDir == "" || !validJSON(result) {
		return
	}
	key := computeCacheKey(j)
	tmp, err := os.CreateTemp(computeCacheDir, key+".*.tmp")
	if err != nil {
		return
	}
	_, werr := tmp.Write(result)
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
