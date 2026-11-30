package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/valyala/fastjson"
)

func setupComputeCache(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	initComputeCache(dir)
	if computeCacheDir == "" {
		t.Fatal("cache not initialised")
	}
	t.Cleanup(func() { computeCacheDir, computeBinHash = "", nil })
	return dir
}

func testComputeCtx(t *testing.T, s string) *computeCtx {
	t.Helper()
	var c computeCtx
	if err := json.Unmarshal([]byte(s), &c); err != nil {
		t.Fatal(err)
	}
	c.prepare()
	return &c
}

const (
	cardX     = `"claude-x":{"kind":"claude","priced":true,"rates":{"input":3,"output":15,"cache_read":0.3,"cache_write":3.75},"lc":null,"lc_threshold":200000}`
	cardX2    = `"claude-x":{"kind":"claude","priced":true,"rates":{"input":5,"output":15,"cache_read":0.3,"cache_write":3.75},"lc":null,"lc_threshold":200000}`
	cardY     = `"gpt-y":{"kind":"flat","priced":true,"rates":{"input":1,"output":2,"cache_read":0.1},"lc":null,"lc_threshold":0}`
	skillsA   = `"skills":{"ok":true,"names":["a"],"name_to_dir":{}}`
	skillsB   = `"skills":{"ok":true,"names":["a","b"],"name_to_dir":{}}`
	tzDay1    = `"tz":[[0,-10800],[1600000000,-7200],[1650000000,-10800]],"tz_max":1800000000`
	tzDay2    = `"tz":[[0,-10800],[1600000000,-7200],[1650000000,-10800],[1850000000,-7200]],"tz_max":1900000000`
	tzChanged = `"tz":[[0,-10800],[1600000000,-7200],[1650000000,-14400]],"tz_max":1800000000`
)

func TestComputeCacheRoundTrip(t *testing.T) {
	setupComputeCache(t)
	c := testComputeCtx(t, `{"v":1,"models":{},`+skillsA+`,`+tzDay1+`}`)
	j := computeJob{kind: "turns", src: "a.jsonl"}
	if _, ok := cachedResult(c, j, 10, 1); ok {
		t.Fatal("hit on an empty cache")
	}
	storeResult(c, j, nil, 10, 1, []byte(`{"x":1}`))
	if b, ok := cachedResult(c, j, 10, 1); !ok || string(b) != `{"x":1}` {
		t.Fatalf("got %q %v", b, ok)
	}
	if _, ok := cachedResult(c, j, 11, 1); ok {
		t.Fatal("a changed size must miss")
	}
	if _, ok := cachedResult(c, computeJob{kind: "turns", src: "a.jsonl", reason: "r"}, 10, 1); ok {
		t.Fatal("another job line must miss")
	}
	storeResult(c, j, nil, 11, 2, []byte(`{"x":2}`))
	if _, err := os.Stat(computeCachePath(computeCacheKey(c, j), 10, 1)); err == nil {
		t.Fatal("the older version was not removed")
	}
	storeResult(c, j, nil, 12, 3, []byte(`not json`))
	if _, ok := cachedResult(c, j, 12, 3); ok {
		t.Fatal("invalid JSON must not be stored")
	}
	old := computeCachePath(computeCacheKey(c, j), 11, 2)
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

// A cold regen starts with no known models: Python learns them from
// need_models and rewrites the context file, and the next regen starts from
// that new file (the time-zone table also moves once a day). Results the
// first run stored must still be served by the second.
func TestComputeCacheWarmRunAfterColdRun(t *testing.T) {
	cacheDir := setupComputeCache(t)
	src := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(src, []byte(strings.Join(countedLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	size, mtime := st.Size(), st.ModTime().UnixNano()
	cold := testComputeCtx(t, `{"v":1,"models":{},`+skillsA+`,`+tzDay1+`}`)
	warm := testComputeCtx(t, `{"v":1,"models":{`+cardX+`,`+cardY+`},`+skillsA+`,`+tzDay2+`}`)

	j := computeJob{kind: "counted", src: src}
	var p fastjson.Parser
	if line := string(computeOne(cold, cacheDir, j, &p)); !strings.Contains(line, `"status":"ok"`) {
		t.Fatalf("cold run: %s", line)
	}
	if _, ok := cachedResult(warm, j, size, mtime); !ok {
		t.Fatal("counted result of the cold run missed on the warm run")
	}

	// turns / session: served while the cards and table entries they read hold.
	turns := computeJob{kind: "turns", src: src}
	var dt computeDeps
	dt.noteCard("claude-x")
	storeResult(warm, turns, &dt, size, mtime, []byte(`{"t":1}`))
	session := computeJob{kind: "session", src: src, reason: "", ws: "", we: ""}
	var ds computeDeps
	ds.noteCard("claude-x")
	ds.noteSecond(1_700_000_000)
	ds.noteSecond(1_620_000_000)
	storeResult(warm, session, &ds, size, mtime, []byte(`{"s":1}`))

	more := testComputeCtx(t, `{"v":1,"models":{`+cardX+`,`+cardY+`,"z":{"kind":"none","priced":false}},`+skillsA+`,`+tzDay1+`}`)
	for _, jb := range []computeJob{turns, session, j} {
		if _, ok := cachedResult(more, jb, size, mtime); !ok {
			t.Errorf("%s: a new model or a moved table end must not invalidate", jb.kind)
		}
	}
	repriced := testComputeCtx(t, `{"v":1,"models":{`+cardX2+`},`+skillsA+`,`+tzDay2+`}`)
	if _, ok := cachedResult(repriced, turns, size, mtime); ok {
		t.Error("turns: a changed card must miss")
	}
	if _, ok := cachedResult(repriced, session, size, mtime); ok {
		t.Error("session: a changed card must miss")
	}
	if _, ok := cachedResult(repriced, j, size, mtime); !ok {
		t.Error("counted reads no card")
	}
	tzc := testComputeCtx(t, `{"v":1,"models":{`+cardX+`},`+skillsA+`,`+tzChanged+`}`)
	if _, ok := cachedResult(tzc, session, size, mtime); ok {
		t.Error("session: a changed offset inside the range must miss")
	}
	if _, ok := cachedResult(tzc, turns, size, mtime); !ok {
		t.Error("turns reads no time-zone table")
	}
	short := testComputeCtx(t, `{"v":1,"models":{`+cardX+`},`+skillsA+`,"tz":[[0,-10800],[1600000000,-7200]],"tz_max":1650000000}`)
	if _, ok := cachedResult(short, session, size, mtime); ok {
		t.Error("session: a table ending inside the range must miss")
	}
	skills := testComputeCtx(t, `{"v":1,"models":{`+cardX+`},`+skillsB+`,`+tzDay2+`}`)
	if _, ok := cachedResult(skills, session, size, mtime); ok {
		t.Error("session: changed skills must miss")
	}
	if _, ok := cachedResult(skills, turns, size, mtime); !ok {
		t.Error("turns reads no skills")
	}
}
