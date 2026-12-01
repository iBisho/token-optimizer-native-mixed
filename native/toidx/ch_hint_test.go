package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const chTestPy = `C:\Python312\python.exe`

type chFixture struct {
	t       *testing.T
	home    string
	proj    string
	root    string // the resolved project root
	snap    string
	dbDir   string
	db      string
	pluginD string // resolved scripts dir
}

func newChFixture(t *testing.T) *chFixture {
	t.Helper()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	plugin := filepath.Join(tmp, "plugin")
	scripts := filepath.Join(plugin, "skills", "token-optimizer", "scripts")
	proj := filepath.Join(home, "proj")
	for _, d := range []string{home, scripts, proj, filepath.Join(proj, ".git")} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(proj, "main.py"), []byte("x = 1\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "TOKEN_OPTIMIZER") || strings.HasPrefix(k, "CLAUDE") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	snap := filepath.Join(tmp, "snap")
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	t.Setenv("TOKEN_OPTIMIZER_CODEMAP_HINT", "1")
	old := ptPluginRoot
	ptPluginRoot = plugin
	t.Cleanup(func() { ptPluginRoot = old; ptWhy = "" })
	ptWhy = ""
	root, ok := ptResolveExisting(proj)
	if !ok {
		t.Skip("cannot resolve the temp dir")
	}
	pd, _ := ptResolveExisting(scripts)
	sum := sha256.Sum256([]byte(root))
	f := &chFixture{t: t, home: home, proj: proj, root: root, snap: snap, pluginD: pd}
	f.dbDir = filepath.Join(snap, "codemap")
	f.db = filepath.Join(f.dbDir, hex.EncodeToString(sum[:])[:16]+"-bounded-v1.db")
	return f
}

func (f *chFixture) index(complete string, paths ...string) {
	f.t.Helper()
	if err := os.MkdirAll(f.dbDir, 0o777); err != nil {
		f.t.Fatal(err)
	}
	db, err := pyConnect(f.db, time.Second, false)
	if err != nil {
		f.t.Fatal(err)
	}
	defer db.close()
	if err := db.script(`CREATE TABLE meta (k TEXT PRIMARY KEY, v TEXT); CREATE TABLE files (fid INTEGER PRIMARY KEY, path TEXT UNIQUE);` +
		`INSERT INTO meta VALUES ('schema','2'),('complete','` + complete + `');`); err != nil {
		f.t.Fatal(err)
	}
	for _, p := range paths {
		if _, err := db.exec("INSERT INTO files (path) VALUES (?)", p); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := db.commit(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *chFixture) payload(extra string) []byte {
	return []byte(`{"hook_event_name": "SubagentStart", "session_id": "s1", "agent_id": "a1", "agent_type": "general-purpose", "cwd": ` +
		pyDumps(f.proj, true, false) + extra + `}`)
}

func chRun(t *testing.T, data []byte) (string, bool) {
	t.Helper()
	var out bytes.Buffer
	ok := chNativeTo(data, chTestPy, time.Now(), &out)
	return out.String(), ok
}

func TestChHint(t *testing.T) {
	f := newChFixture(t)
	f.index("1", "pkg/a.py", "z.py")
	text := "[Token Optimizer] Code map: inspect a file with `'" + chTestPy + "' '" + filepath.Join(f.pluginD, "codemap.py") + "' outline pkg/a.py`."
	want := pyDumps(pyObj{{"hookSpecificOutput", pyObj{{"hookEventName", "SubagentStart"}, {"additionalContext", text}}}}, true, false) + "\n"
	out, ok := chRun(t, f.payload(""))
	if !ok {
		t.Fatalf("handed off: %s", ptWhy)
	}
	if out != want {
		t.Fatalf("got  %q\nwant %q", out, want)
	}
	if _, err := os.Stat(filepath.Join(f.dbDir, "hint-"+shaHex("s1:a1"))); err != nil {
		t.Errorf("marker: %v", err)
	}
	// the same (session, agent) is hinted once
	if out, ok := chRun(t, f.payload("")); !ok || out != "" {
		t.Errorf("second call: %v %q", ok, out)
	}
	// another agent of the session is hinted again
	if out, ok := chRun(t, []byte(strings.Replace(string(f.payload("")), `"a1"`, `"a2"`, 1))); !ok || !strings.Contains(out, "SubagentStart") {
		t.Errorf("other agent: %v %q", ok, out)
	}
}

func shaHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestChSilent(t *testing.T) {
	f := newChFixture(t)
	f.index("1", "a.py")
	silent := func(label string, data []byte) {
		t.Helper()
		out, ok := chRun(t, data)
		if !ok || out != "" {
			t.Errorf("%s: ok=%v out=%q (%s)", label, ok, out, ptWhy)
		}
	}
	silent("empty payload", []byte("{}"))
	silent("skipped agent", []byte(strings.Replace(string(f.payload("")), "general-purpose", "web-fetch", 1)))
	silent("no cwd", []byte(`{"session_id": "s1", "agent_type": "x"}`))
	silent("no session", []byte(`{"cwd": `+pyDumps(f.proj, true, false)+`}`))
	silent("cwd is home", []byte(`{"session_id": "s", "cwd": `+pyDumps(f.home, true, false)+`}`))
	silent("cwd missing", []byte(`{"session_id": "s", "cwd": `+pyDumps(filepath.Join(f.home, "nope"), true, false)+`}`))
	silent("cwd is a file", []byte(`{"session_id": "s", "cwd": `+pyDumps(filepath.Join(f.proj, "main.py"), true, false)+`}`))
	t.Setenv("TOKEN_OPTIMIZER_CODEMAP_HINT", "0")
	silent("hint off", f.payload(""))
	t.Setenv("TOKEN_OPTIMIZER_CODEMAP_HINT", "")
	os.Unsetenv("TOKEN_OPTIMIZER_CODEMAP_HINT")
	silent("hint off by default", f.payload(""))
	t.Setenv("TOKEN_OPTIMIZER_CODEMAP_HINT", "1")
	t.Setenv("TOKEN_OPTIMIZER_CODEMAP", "0")
	silent("codemap off", f.payload(""))
	t.Setenv("TOKEN_OPTIMIZER_CODEMAP", "")
	os.Unsetenv("TOKEN_OPTIMIZER_CODEMAP")
	// a project without code
	if err := os.Remove(filepath.Join(f.proj, "main.py")); err != nil {
		t.Fatal(err)
	}
	silent("no code", f.payload(""))
	// an index without rows hints nothing, but still takes the marker
	if err := os.Remove(f.db); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.proj, "main.py"), []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
	f.index("1")
	silent("no files in the index", f.payload(""))
	if _, err := os.Stat(filepath.Join(f.dbDir, "hint-"+shaHex("s1:a1"))); err != nil {
		t.Errorf("the marker is taken before the text is built: %v", err)
	}
}

func TestChHandOff(t *testing.T) {
	f := newChFixture(t)
	handoff := func(label string, data []byte) {
		t.Helper()
		ptWhy = ""
		if out, ok := chRun(t, data); ok {
			t.Errorf("%s: answered natively: %q", label, out)
		}
	}
	handoff("no index", f.payload(""))
	if ptWhy != "index_build" {
		t.Errorf("reason %q", ptWhy)
	}
	f.index("0", "a.py")
	handoff("incomplete index", f.payload(""))
	// a fresh .building lock: a build is running, no hint
	lock := strings.TrimSuffix(f.db, ".db") + ".building"
	if err := os.WriteFile(lock, []byte("1"), 0o666); err != nil {
		t.Fatal(err)
	}
	if out, ok := chRun(t, f.payload("")); !ok || out != "" {
		t.Errorf("fresh lock: %v %q", ok, out)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(lock, old, old)
	handoff("stale lock", f.payload(""))
	handoff("relative cwd", []byte(`{"session_id": "s", "cwd": "proj"}`))
	handoff("tilde cwd", []byte(`{"session_id": "s", "cwd": "~/proj"}`))
	handoff("non-str cwd", []byte(`{"session_id": "s", "cwd": ["x"]}`))
	handoff("not an object", []byte(`[1]`))
	if err := os.WriteFile(f.db, []byte("not a database"), 0o666); err != nil {
		t.Fatal(err)
	}
	handoff("corrupt index", f.payload(""))
}

func TestChCleanHints(t *testing.T) {
	dir := t.TempDir()
	oldF, newF := filepath.Join(dir, "hint-old"), filepath.Join(dir, "hint-new")
	other := filepath.Join(dir, "keep.db")
	for _, p := range []string{oldF, newF, other} {
		if err := os.WriteFile(p, nil, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-8 * 24 * time.Hour)
	_ = os.Chtimes(oldF, past, past)
	_ = os.Chtimes(other, past, past)
	chCleanHints(dir, time.Now())
	if isFileFollow(oldF) || !isFileFollow(newF) || !isFileFollow(other) {
		t.Errorf("old=%v new=%v other=%v", isFileFollow(oldF), isFileFollow(newF), isFileFollow(other))
	}
}

func TestChHasCode(t *testing.T) {
	mk := func(files ...string) string {
		root := t.TempDir()
		for _, f := range files {
			p := filepath.Join(root, filepath.FromSlash(f))
			_ = os.MkdirAll(filepath.Dir(p), 0o777)
			if err := os.WriteFile(p, nil, 0o666); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	cases := []struct {
		name  string
		files []string
		code  bool
	}{
		{"py at the root", []string{"a.py"}, true},
		{"upper case suffix", []string{"A.TS"}, true},
		{"nested", []string{"src/lib/a.mjs"}, true},
		{"dot py only", []string{".py"}, false},
		{"txt", []string{"a.txt", "b.md"}, false},
		{"skipped dirs", []string{"node_modules/a.js", "build/a.py", ".hidden/a.py", "vendor/x.ts"}, false},
		{"ext unsupported", []string{"a.pyc", "a.py.bak"}, false},
	}
	for _, c := range cases {
		got, sure := chHasCode(mk(c.files...))
		if !sure || got != c.code {
			t.Errorf("%s: got %v sure=%v", c.name, got, sure)
		}
	}
	// the root's own count over the limit decides alone (no code: False)
	var many []string
	for i := 0; i < 450; i++ {
		many = append(many, "f"+string(rune('a'+i%26))+strings.Repeat("x", i/26)+".txt")
	}
	if got, sure := chHasCode(mk(many...)); got || !sure {
		t.Errorf("450 root files: %v %v", got, sure)
	}
	// ... but code among them still wins
	if got, sure := chHasCode(mk(append(many, "main.py")...)); !got || !sure {
		t.Errorf("450 root files with code: %v %v", got, sure)
	}
	// a subtree that pushes the count past the limit depends on the listing order
	var deep []string
	for i := 0; i < 450; i++ {
		deep = append(deep, "sub/f"+strings.Repeat("y", i%40)+string(rune('a'+i%26))+strings.Repeat("z", i/26)+".txt")
	}
	if _, sure := chHasCode(mk(deep...)); sure {
		t.Error("an over-limit subtree must hand off")
	}
}

func TestChShlexQuote(t *testing.T) {
	for in, want := range map[string]string{
		"":                      "''",
		"abc":                   "abc",
		"a_b-c.d/e:f=g,h+i%j@k": "a_b-c.d/e:f=g,h+i%j@k",
		"a b":                   "'a b'",
		`C:\Users\x\codemap.py`: `'C:\Users\x\codemap.py'`,
		"it's":                  `'it'"'"'s'`,
		"a$b":                   "'a$b'",
		"é":                     "'é'",
	} {
		if got := chShlexQuote(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestChPins(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range chPins {
		blob, ok := cachedBlobID(filepath.Join(root, filepath.FromSlash(p.rel)))
		if !ok || blob != p.blob {
			t.Errorf("%s: blob %s, pinned %s: re-check native/toidx/ch_hint.go against it, then update the pin", p.rel, blob, p.blob)
		}
	}
}

func TestChEligible(t *testing.T) {
	if !chEligible(chScriptRel, nil) || chEligible(chScriptRel, []string{"x"}) || chEligible("hooks/x.py", nil) {
		t.Error("eligibility")
	}
}
