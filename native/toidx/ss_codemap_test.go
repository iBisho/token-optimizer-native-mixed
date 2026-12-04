package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type ssCmSpawns struct {
	calls [][]string
	ok    bool
}

func ssCmFakeSpawn(t *testing.T, ok bool) *ssCmSpawns {
	t.Helper()
	s := &ssCmSpawns{ok: ok}
	old := ssCodemapSpawn
	ssCodemapSpawn = func(argv, env []string, cwd string) bool {
		s.calls = append(s.calls, argv)
		return s.ok
	}
	t.Cleanup(func() { ssCodemapSpawn = old })
	return s
}

// ssCmRun runs the hint step for a payload: stdout, or ok=false on a hand-off.
func ssCmRun(t *testing.T, f *chFixture, in map[string]any) (string, bool) {
	t.Helper()
	t.Setenv("TOKEN_OPTIMIZER_ROUTING", "")
	t.Setenv("PYTEST_CURRENT_TEST", "")
	c := &ssCtx{in: in, now: time.Now(), interp: chTestPy, plan: hookPlan{root: ptPluginRoot},
		home: filepath.Join(f.home, ".claude"), snap: f.snap}
	return ptQTry(func() string {
		ssCodemapHint(c)
		return c.out.String()
	})
}

func ssCmPayload(f *chFixture) map[string]any {
	return map[string]any{"hook_event_name": "SessionStart", "session_id": "s1", "source": "startup", "cwd": f.proj}
}

func TestSsCodemapHint(t *testing.T) {
	f := newChFixture(t)
	sp := ssCmFakeSpawn(t, true)
	f.index("1", "pkg/a.py", "z.py")
	want := "[Token Optimizer] Code map: inspect a file with `'" + chTestPy + "' '" + filepath.Join(f.pluginD, "codemap.py") + "' outline pkg/a.py`.\n"
	out, ok := ssCmRun(t, f, ssCmPayload(f))
	if !ok {
		t.Fatalf("handed off: %s", ptWhy)
	}
	if out != want {
		t.Fatalf("got  %q\nwant %q", out, want)
	}
	if _, err := os.Stat(filepath.Join(f.dbDir, "hint-"+shaHex("s1"))); err != nil {
		t.Errorf("marker: %v", err)
	}
	if out, ok := ssCmRun(t, f, ssCmPayload(f)); !ok || out != "" {
		t.Errorf("second start: %v %q", ok, out)
	}
	if len(sp.calls) != 0 {
		t.Errorf("a complete index was warmed: %v", sp.calls)
	}
}

func TestSsCodemapSilent(t *testing.T) {
	f := newChFixture(t)
	ssCmFakeSpawn(t, true)
	f.index("1", "a.py")
	silent := func(label string, in map[string]any) {
		t.Helper()
		if out, ok := ssCmRun(t, f, in); !ok || out != "" {
			t.Errorf("%s: ok=%v out=%q (%s)", label, ok, out, ptWhy)
		}
	}
	silent("empty payload", map[string]any{})
	silent("no session", map[string]any{"cwd": f.proj})
	silent("cwd is home", map[string]any{"session_id": "s", "cwd": f.home})
	t.Setenv("TOKEN_OPTIMIZER_CODEMAP_HINT", "0")
	silent("hint off", ssCmPayload(f))
}

func TestSsCodemapWarm(t *testing.T) {
	f := newChFixture(t)
	sp := ssCmFakeSpawn(t, true)
	lock := strings.TrimSuffix(f.db, ".db") + ".building"

	// no index: lock + detached build, no hint
	out, ok := ssCmRun(t, f, ssCmPayload(f))
	if !ok || out != "" {
		t.Fatalf("ok=%v out=%q (%s)", ok, out, ptWhy)
	}
	wantArgv := []string{chTestPy, filepath.Join(f.pluginD, "codemap.py"), "refresh", "--root", f.root,
		"--budget", "120", "--quiet", "--background"}
	if len(sp.calls) != 1 || strings.Join(sp.calls[0], "|") != strings.Join(wantArgv, "|") {
		t.Fatalf("spawns %q", sp.calls)
	}
	if data, err := os.ReadFile(lock); err != nil || string(data) != itoa64(int64(os.Getpid())) {
		t.Errorf("lock %q %v", data, err)
	}
	// the fresh lock: a build is running, no second spawn
	if out, ok := ssCmRun(t, f, ssCmPayload(f)); !ok || out != "" || len(sp.calls) != 1 {
		t.Errorf("fresh lock: ok=%v out=%q spawns=%d", ok, out, len(sp.calls))
	}
	// an incomplete index with a stale lock: warmed again, still no hint
	f.index("0", "a.py")
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(lock, old, old)
	if out, ok := ssCmRun(t, f, ssCmPayload(f)); !ok || out != "" || len(sp.calls) != 2 {
		t.Errorf("incomplete: ok=%v out=%q spawns=%d", ok, out, len(sp.calls))
	}
	// a failed spawn: no hint either
	sp.ok = false
	_ = os.Chtimes(lock, old, old)
	if out, ok := ssCmRun(t, f, ssCmPayload(f)); !ok || out != "" || len(sp.calls) != 3 {
		t.Errorf("failed spawn: ok=%v out=%q spawns=%d", ok, out, len(sp.calls))
	}
}

// A complete index of another schema is rebuilt, and session_text still hints
// from it (its own re-check ignores the schema).
func TestSsCodemapOldSchemaStillHints(t *testing.T) {
	f := newChFixture(t)
	sp := ssCmFakeSpawn(t, true)
	if err := os.MkdirAll(f.dbDir, 0o777); err != nil {
		t.Fatal(err)
	}
	db, err := pyConnect(f.db, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.script(`CREATE TABLE meta (k TEXT PRIMARY KEY, v TEXT); CREATE TABLE files (fid INTEGER PRIMARY KEY, path TEXT UNIQUE);` +
		`INSERT INTO meta VALUES ('schema','1'),('complete','1'); INSERT INTO files (path) VALUES ('b.py');`); err != nil {
		t.Fatal(err)
	}
	if err := db.commit(); err != nil {
		t.Fatal(err)
	}
	db.close()
	out, ok := ssCmRun(t, f, ssCmPayload(f))
	if !ok || !strings.Contains(out, " outline b.py`.") || len(sp.calls) != 1 {
		t.Errorf("ok=%v out=%q spawns=%d (%s)", ok, out, len(sp.calls), ptWhy)
	}
}

func TestSsCodemapHandOff(t *testing.T) {
	f := newChFixture(t)
	ssCmFakeSpawn(t, true)
	for label, in := range map[string]map[string]any{
		"relative cwd": {"session_id": "s", "cwd": "proj"},
		"non-str cwd":  {"session_id": "s", "cwd": []any{"x"}},
	} {
		if out, ok := ssCmRun(t, f, in); ok {
			t.Errorf("%s: answered natively: %q", label, out)
		}
	}
	// a hand-off the routing step would make is taken before the hint marker
	f.index("1", "a.py")
	ptQWrite(t, filepath.Join(f.snap, ssRoutingTrimsFile), `{"kind": "trim"}`+"\n")
	if _, ok := ssCmRun(t, f, ssCmPayload(f)); ok {
		t.Fatal("routing plan did not hand off")
	}
	if _, err := os.Stat(filepath.Join(f.dbDir, "hint-"+shaHex("s1"))); err == nil {
		t.Error("hint marker taken before a hand-off")
	}
}

func TestSsCodemapCleanup(t *testing.T) {
	c := &ssCtx{in: map[string]any{}}
	out, ok := ptQTry(func() string {
		ssCodemapCleanup(c)
		return c.out.String() + c.err.String()
	})
	if runtime.GOOS == "windows" {
		if !ok || out != "" {
			t.Errorf("windows cleanup: ok=%v out=%q", ok, out)
		}
	} else if ok {
		t.Error("posix cleanup must hand off")
	}
}
