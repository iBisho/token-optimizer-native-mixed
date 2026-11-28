package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestComputeCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	initComputeCache(dir, []byte(`{"v":1}`))
	if computeCacheDir == "" {
		t.Fatal("cache not initialised")
	}
	t.Cleanup(func() { computeCacheDir, computeKeyBase = "", nil })
	j := computeJob{kind: "turns", src: "a.jsonl"}
	if _, ok := cachedResult(j, 10, 1); ok {
		t.Fatal("hit on an empty cache")
	}
	storeResult(j, 10, 1, []byte(`{"x":1}`))
	if b, ok := cachedResult(j, 10, 1); !ok || string(b) != `{"x":1}` {
		t.Fatalf("got %q %v", b, ok)
	}
	if _, ok := cachedResult(j, 11, 1); ok {
		t.Fatal("a changed size must miss")
	}
	if _, ok := cachedResult(computeJob{kind: "turns", src: "a.jsonl", reason: "r"}, 10, 1); ok {
		t.Fatal("another job line must miss")
	}
	storeResult(j, 11, 2, []byte(`{"x":2}`))
	if _, err := os.Stat(computeCachePath(computeCacheKey(j), 10, 1)); err == nil {
		t.Fatal("the older version was not removed")
	}
	storeResult(j, 12, 3, []byte(`not json`))
	if _, ok := cachedResult(j, 12, 3); ok {
		t.Fatal("invalid JSON must not be stored")
	}
	old := computeCachePath(computeCacheKey(j), 11, 2)
	past := time.Now().Add(-2 * computeCacheTTL)
	os.Chtimes(old, past, past)
	pruneComputeCache(computeCacheDir, time.Now().Add(-computeCacheTTL))
	if _, err := os.Stat(old); err == nil {
		t.Fatal("stale entry not pruned")
	}
	if m, _ := filepath.Glob(filepath.Join(computeCacheDir, "*.tmp")); len(m) != 0 {
		t.Fatalf("temp files left: %v", m)
	}
}
