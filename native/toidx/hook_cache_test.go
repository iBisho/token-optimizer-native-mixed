package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHookHashCache(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	hookCacheData, hookCacheDirty = nil, false
	defer func() { hookCacheData, hookCacheDirty = nil, false }()
	dir := t.TempDir()
	p := filepath.Join(dir, "m.py")
	if err := os.WriteFile(p, []byte("a = 1\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(p, old, old)
	want := gitBlobID([]byte("a = 1\n"))
	if got, ok := cachedBlobID(p); !ok || got != want {
		t.Fatalf("blob %q", got)
	}
	hookCacheSave()
	if _, err := os.Stat(filepath.Join(home, ".cache", "token-optimizer", "native-hook", "hash-cache-v1.json")); err != nil && privateFile(p, nil) {
		t.Error("cache not written")
	}
	// A change of size or mtime recomputes.
	if err := os.WriteFile(p, []byte("a = 222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(p, old, old)
	if got, _ := cachedBlobID(p); got != gitBlobID([]byte("a = 222\n")) {
		t.Errorf("stale blob after a size change: %q", got)
	}
	// A fresh file is hashed but not cached.
	q := filepath.Join(dir, "n.py")
	_ = os.WriteFile(q, []byte("b"), 0o600)
	if _, ok := cachedBlobID(q); !ok {
		t.Fatal("fresh")
	}
	if _, cached := hookCacheData.Files[q]; cached {
		t.Error("a file modified just now must not be cached")
	}
	// sourceDigest through the cache matches the direct one.
	src := t.TempDir()
	for _, n := range []string{"a.go", "go.mod", "go.sum"} {
		_ = os.WriteFile(filepath.Join(src, n), []byte(n+"\r\n"), 0o600)
		_ = os.Chtimes(filepath.Join(src, n), old, old)
	}
	d1, ok1 := sourceDigest(src)
	d2, ok2 := cachedSourceDigest(src)
	d3, _ := cachedSourceDigest(src)
	if !ok1 || !ok2 || d1 != d2 || d2 != d3 {
		t.Errorf("digest %q %q %q", d1, d2, d3)
	}
}
