package main

// hook_cache.go: a stat-keyed cache of the hashes the hook front door
// recomputes on every call (the git blob ids pinsMatch checks and the
// sourceDigest a release copy is matched against). An entry is used only
// when the file's path, size and modification time all match what was
// hashed; anything else recomputes. Files modified in the last two seconds
// are never cached (a same-size rewrite within one mtime tick would look
// unchanged). The cache lives next to the interpreter record and is trusted
// only under the same privateFile check.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
)

type hookHashCache struct {
	Files   map[string]hookCachedFile   `json:"files"`
	Digests map[string]hookCachedDigest `json:"digests"`
}

type hookCachedFile struct {
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime_ns"`
	Blob  string `json:"blob"`
}

type hookCachedDigest struct {
	Fingerprint string `json:"fingerprint"`
	Digest      string `json:"digest"`
}

var (
	hookCacheMu    sync.Mutex
	hookCacheData  *hookHashCache
	hookCacheDirty bool
)

func hookCachePath() (string, bool) {
	rec, ok := hookRecordPath()
	if !ok {
		return "", false
	}
	return filepath.Join(filepath.Dir(rec), "hash-cache-v1.json"), true
}

// hookCacheLoad returns the cache (empty when absent, unreadable or not private).
func hookCacheLoad() *hookHashCache {
	if hookCacheData != nil {
		return hookCacheData
	}
	c := &hookHashCache{Files: map[string]hookCachedFile{}, Digests: map[string]hookCachedDigest{}}
	hookCacheData = c
	p, ok := hookCachePath()
	if !ok {
		return c
	}
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 || !privateFile(p, st) {
		return c
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return c
	}
	var loaded hookHashCache
	if json.Unmarshal(data, &loaded) == nil {
		if loaded.Files != nil {
			c.Files = loaded.Files
		}
		if loaded.Digests != nil {
			c.Digests = loaded.Digests
		}
	}
	return c
}

// hookCacheSave writes the cache back when an entry changed (best effort).
func hookCacheSave() {
	hookCacheMu.Lock()
	defer hookCacheMu.Unlock()
	if !hookCacheDirty || hookCacheData == nil {
		return
	}
	hookCacheDirty = false
	p, ok := hookCachePath()
	if !ok {
		return
	}
	data, err := json.Marshal(hookCacheData)
	if err != nil || os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".hash-cache-*.tmp")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr != nil || cerr != nil || os.Chmod(tmp.Name(), 0o600) != nil || os.Rename(tmp.Name(), p) != nil {
		_ = os.Remove(tmp.Name())
	}
}

func hookCacheable(st os.FileInfo) bool {
	return time.Since(st.ModTime()) > 2*time.Second
}

// cachedBlobID is gitBlobID(os.ReadFile(path)) through the cache.
func cachedBlobID(path string) (string, bool) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	hookCacheMu.Lock()
	c := hookCacheLoad()
	e, hit := c.Files[path]
	hookCacheMu.Unlock()
	if hit && e.Size == st.Size() && e.Mtime == st.ModTime().UnixNano() {
		return e.Blob, true
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	blob := gitBlobID(data)
	if hookCacheable(st) && int64(len(data)) == st.Size() {
		hookCacheMu.Lock()
		c.Files[path] = hookCachedFile{Size: st.Size(), Mtime: st.ModTime().UnixNano(), Blob: blob}
		hookCacheDirty = true
		hookCacheMu.Unlock()
	}
	return blob, true
}

// cachedSourceDigest is sourceDigest(dir) through the cache: the fingerprint
// is every hashed file's name, size and modification time.
func cachedSourceDigest(dir string) (string, bool) {
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return "", false
	}
	for i, n := range names {
		names[i] = filepath.Base(n)
	}
	names = append(names, "go.mod", "go.sum")
	sort.Strings(names)
	h := sha256.New()
	cacheable := true
	for _, n := range names {
		st, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			return sourceDigest(dir)
		}
		cacheable = cacheable && hookCacheable(st)
		h.Write([]byte(n + "\x00" + strconv.FormatInt(st.Size(), 10) + "\x00" + strconv.FormatInt(st.ModTime().UnixNano(), 10) + "\x00"))
	}
	fp := hex.EncodeToString(h.Sum(nil))
	key, _ := filepath.Abs(dir)
	hookCacheMu.Lock()
	c := hookCacheLoad()
	e, hit := c.Digests[key]
	hookCacheMu.Unlock()
	if hit && e.Fingerprint == fp {
		return e.Digest, true
	}
	d, ok := sourceDigest(dir)
	if ok && cacheable {
		hookCacheMu.Lock()
		c.Digests[key] = hookCachedDigest{Fingerprint: fp, Digest: d}
		hookCacheDirty = true
		hookCacheMu.Unlock()
	}
	return d, ok
}
