package main

// TestPostToolGolden replays the PostToolUse golden fixtures recorded from
// the Python runner (native/tests/hook_equivalence.py --record) in-process:
// it rebuilds each scenario's home, feeds the payloads to the native entry,
// and compares the path taken, stdout and the dump_state of the home with
// what Python produced. Regenerate the fixtures with
//
//	python native/tests/hook_equivalence.py --record native/toidx/testdata/posttool

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

const goldenDir = "testdata/posttool"

var (
	goldenMeasureRe  = regexp.MustCompile(`python3? (?:"[^"]*measure\.py"|'[^']*measure\.py'|[^\s"']*measure\.py)`)
	goldenISORe      = regexp.MustCompile(`[0-9]{4}-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9](\.[0-9]+)?([+-][0-9][0-9]:[0-9][0-9])?`)
	goldenID32Re     = regexp.MustCompile(`[0-9a-f]{32}`)
	goldenFallbackRe = regexp.MustCompile(`fallback-[0-9a-f]{12}`)
)

type goldenRoot struct{ name, path string }

func goldenVariants(p string) [][2]string {
	return [][2]string{{strings.Trim(pyDumps(p, true, false), `"`), ":json"}, {p, ""}, {filepath.ToSlash(p), ":fwd"}}
}

func goldenMask(s string, roots []goldenRoot) string {
	s = goldenMeasureRe.ReplaceAllString(s, "<measure>")
	for _, r := range roots {
		for _, v := range goldenVariants(r.path) {
			s = strings.ReplaceAll(s, v[0], "<"+r.name+v[1]+">")
		}
	}
	return s
}

func goldenUnmask(s string, roots []goldenRoot) string {
	for _, r := range roots {
		for _, v := range goldenVariants(r.path) {
			s = strings.ReplaceAll(s, "<"+r.name+v[1]+">", v[0])
		}
	}
	return s
}

func goldenBytes(v any, roots []goldenRoot) ([]byte, error) {
	o, ok := v.(pyObj)
	if !ok {
		return nil, fmt.Errorf("not an object: %v", v)
	}
	if t, ok := pyObjGet(o, "text"); ok {
		return []byte(goldenUnmask(t.(string), roots)), nil
	}
	b, _ := pyObjGet(o, "b64")
	return base64.StdEncoding.DecodeString(b.(string))
}

func goldenStr(o pyObj, k string) string {
	v, _ := pyObjGet(o, k)
	s, _ := v.(string)
	return s
}

func goldenInt(v any) int64 {
	n, _ := v.(json.Number)
	i, _ := strconv.ParseInt(string(n), 10, 64)
	return i
}

// goldenEnv resets the environment the way posttool_checks builds it.
func goldenEnv(t *testing.T, home, root string, extra pyObj) {
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "TOKEN_OPTIMIZER") || strings.HasPrefix(k, "CLAUDE") || strings.HasPrefix(k, "PYTHON") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", filepath.Join(home, "snap"))
	t.Setenv("TOKEN_OPTIMIZER_NO_PROC_SCAN", "1")
	t.Setenv("CLAUDE_PLUGIN_ROOT", root)
	for _, kv := range extra {
		t.Setenv(kv.k, kv.v.(string))
	}
}

func goldenRebuild(t *testing.T, home string, pre []any, roots []goldenRoot) {
	now := time.Now()
	type stamp struct {
		path string
		age  int64
		dir  bool
	}
	var stamps []stamp
	for _, e := range pre {
		o := e.(pyObj)
		rel := goldenStr(o, "path")
		p := filepath.Join(home, filepath.FromSlash(rel))
		age, _ := pyObjGet(o, "age")
		switch goldenStr(o, "kind") {
		case "dir":
			if err := os.MkdirAll(p, 0o777); err != nil {
				t.Fatal(err)
			}
			stamps = append(stamps, stamp{p, goldenInt(age), true})
		case "file":
			data, err := goldenBytes(o, roots)
			if err != nil {
				t.Fatal(err)
			}
			_ = os.MkdirAll(filepath.Dir(p), 0o777)
			if err := os.WriteFile(p, data, 0o666); err != nil {
				t.Fatal(err)
			}
			stamps = append(stamps, stamp{p, goldenInt(age), false})
		case "db":
			_ = os.MkdirAll(filepath.Dir(p), 0o777)
			db, err := pyConnect(p, time.Second, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.c.Exec(goldenUnmask(goldenStr(o, "sql"), roots)); err != nil {
				t.Fatalf("%s: %v", rel, err)
			}
			if jm := goldenStr(o, "journal_mode"); jm != "" && jm != "delete" {
				if _, err := db.query("PRAGMA journal_mode=" + jm); err != nil {
					t.Fatal(err)
				}
			}
			db.close()
			stamps = append(stamps, stamp{p, goldenInt(age), false})
		}
	}
	// Files first, then directories deepest first (writing a file bumps its dir).
	sort.SliceStable(stamps, func(i, j int) bool {
		if stamps[i].dir != stamps[j].dir {
			return !stamps[i].dir
		}
		return len(stamps[i].path) > len(stamps[j].path)
	})
	for _, s := range stamps {
		if s.age > 0 {
			ts := now.Add(-time.Duration(s.age) * time.Second)
			_ = os.Chtimes(s.path, ts, ts)
		}
	}
}

// goldenDumpState is hook_equivalence.dump_state(home) before path masking.
func goldenDumpState(t *testing.T, home string) pyObj {
	type file struct {
		name string
		val  any
	}
	var files []file
	var dbs []string
	_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == home {
			return nil
		}
		rel := filepath.ToSlash(strings.TrimPrefix(p, home+string(filepath.Separator)))
		if strings.HasPrefix(rel, ".cache") || d.IsDir() || strings.HasSuffix(rel, "-wal") || strings.HasSuffix(rel, "-shm") || strings.HasSuffix(rel, ".guard") {
			return nil
		}
		name := goldenFallbackRe.ReplaceAllString(goldenID32Re.ReplaceAllString(rel, "<id>"), "fallback-<id>")
		ext := filepath.Ext(rel)
		switch {
		case ext == ".lease":
			files = append(files, file{name, "<lease>"})
		case strings.Contains(rel, "tool-archive/") && (ext == ".json" || ext == ".jsonl"):
			data, _ := os.ReadFile(p)
			files = append(files, file{name, goldenISORe.ReplaceAllString(string(data), "<iso>")})
		case ext == ".json" && strings.Contains(filepath.Base(rel), "redact-patterns-status"):
			data, _ := os.ReadFile(p)
			text := strings.ReplaceAll(string(data), strings.Trim(pyDumps(home, true, false), `"`), "<home>")
			files = append(files, file{name, goldenISORe.ReplaceAllString(text, "<iso>")})
		case ext != ".db":
			st, _ := os.Stat(p)
			files = append(files, file{name, json.Number(strconv.FormatInt(st.Size(), 10))})
		}
		if ext == ".db" {
			dbs = append(dbs, p)
		}
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	var fl []any
	for _, f := range files {
		fl = append(fl, []any{f.name, f.val})
	}
	tsCols := map[string]bool{"timestamp": true, "last_ts": true, "served_at": true, "cached_at": true, "last_access": true, "created": true}
	type dbOut struct {
		key string
		val pyObj
	}
	var dbOuts []dbOut
	for _, p := range dbs {
		db, ok := pyConnectRO(p, time.Second)
		if !ok {
			t.Fatalf("open %s", p)
		}
		jm, _ := db.queryRow("PRAGMA journal_mode")
		tables, err := db.query("SELECT name, sql FROM sqlite_master WHERE type IN ('table', 'index', 'trigger') ORDER BY name")
		if err != nil {
			t.Fatal(err)
		}
		var schema []any
		var rows pyObj
		for _, tb := range tables {
			name, _ := tb[0].(string)
			sql, hasSQL := tb[1].(string)
			shadow := strings.HasPrefix(name, "tool_outputs_fts_")
			if shadow || !hasSQL {
				schema = append(schema, []any{name, nil})
			} else {
				schema = append(schema, []any{name, sql})
			}
			if shadow || !hasSQL || !strings.HasPrefix(strings.ToUpper(sql), "CREATE TABLE") || name == "sqlite_sequence" {
				continue
			}
			cols, err := db.query(`SELECT name FROM pragma_table_info('` + strings.ReplaceAll(name, "'", "''") + `')`)
			if err != nil {
				t.Fatal(err)
			}
			data, err := db.query(`SELECT * FROM "` + name + `" ORDER BY rowid`)
			if err != nil {
				t.Fatal(err)
			}
			var out []any
			for _, r := range data {
				rec := map[string]any{}
				for i, c := range cols {
					rec[c[0].(string)] = r[i]
				}
				if name == "compression_events" && rec["feature"] == "bash_compress_skipped" {
					if d, _ := rec["detail"].(string); strings.Contains(d, `"reason": "hook_budget"`) {
						continue
					}
				}
				vals := make([]any, len(r))
				for i, v := range r {
					col := cols[i][0].(string)
					switch x := v.(type) {
					case nil:
						vals[i] = nil
					case string:
						if tsCols[col] {
							vals[i] = "<ts>"
						} else {
							vals[i] = goldenISORe.ReplaceAllString(x, "<iso>")
						}
					case int64:
						if tsCols[col] {
							vals[i] = "<ts>"
						} else {
							vals[i] = json.Number(strconv.FormatInt(x, 10))
						}
					case float64:
						if tsCols[col] {
							vals[i] = "<ts>"
						} else {
							vals[i] = x
						}
					case []byte:
						if tsCols[col] {
							vals[i] = "<ts>"
						} else {
							vals[i] = pyObj{{"b64", base64.StdEncoding.EncodeToString(x)}}
						}
					}
				}
				out = append(out, vals)
			}
			if out == nil {
				out = []any{}
			}
			rows = append(rows, pyKV{name, out})
		}
		db.close()
		if schema == nil {
			schema = []any{}
		}
		if rows == nil {
			rows = pyObj{}
		}
		rel := filepath.ToSlash(strings.TrimPrefix(p, home+string(filepath.Separator)))
		var jmv any
		if jm != nil {
			jmv = jm[0]
		}
		dbOuts = append(dbOuts, dbOut{goldenFallbackRe.ReplaceAllString(rel, "fallback-<id>"),
			pyObj{{"journal_mode", jmv}, {"schema", schema}, {"rows", rows}}})
	}
	sort.Slice(dbOuts, func(i, j int) bool { return dbOuts[i].key < dbOuts[j].key })
	dbo := pyObj{}
	for _, d := range dbOuts {
		dbo = append(dbo, pyKV{d.key, d.val})
	}
	if fl == nil {
		fl = []any{}
	}
	return pyObj{{"files", fl}, {"db", dbo}}
}

func goldenMaskTree(v any, roots []goldenRoot) any {
	switch x := v.(type) {
	case string:
		return goldenMask(x, roots)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = goldenMaskTree(e, roots)
		}
		return out
	case pyObj:
		out := make(pyObj, len(x))
		for i, kv := range x {
			out[i] = pyKV{kv.k, goldenMaskTree(kv.v, roots)}
		}
		return out
	}
	return v
}

// goldenFirstDiff names the first element where the two states differ.
func goldenFirstDiff(path string, a, b any) string {
	if pyDumps(a, false, false) == pyDumps(b, false, false) {
		return ""
	}
	switch x := a.(type) {
	case pyObj:
		if y, ok := b.(pyObj); ok {
			for _, kv := range x {
				yv, _ := pyObjGet(y, kv.k)
				if d := goldenFirstDiff(path+"/"+kv.k, kv.v, yv); d != "" {
					return d
				}
			}
			for _, kv := range y {
				if _, ok := pyObjGet(x, kv.k); !ok {
					return fmt.Sprintf("%s/%s: only in Go", path, kv.k)
				}
			}
		}
	case []any:
		if y, ok := b.([]any); ok {
			for i := 0; i < min(len(x), len(y)); i++ {
				if d := goldenFirstDiff(fmt.Sprintf("%s[%d]", path, i), x[i], y[i]); d != "" {
					return d
				}
			}
			if len(x) != len(y) {
				return fmt.Sprintf("%s: Python has %d items, Go %d", path, len(x), len(y))
			}
		}
	}
	return fmt.Sprintf("%s:\n  Python: %.600s\n  Go:     %.600s", path, pyDumps(a, false, false), pyDumps(b, false, false))
}

func TestPostToolGolden(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(goldenDir, "*.json"))
	if len(files) == 0 {
		t.Skip("no golden fixtures yet (record them with hook_equivalence.py --record)")
	}
	repoRoot, _ := filepath.Abs(filepath.Join("..", ".."))
	if r, ok := ptResolveExisting(repoRoot); ok {
		repoRoot = r
	}
	workDef := pyObj{}
	if raw, err := os.ReadFile(filepath.Join(goldenDir, "_work.json")); err == nil {
		v, err := pyJSONLoads(string(raw))
		if err != nil {
			t.Fatal(err)
		}
		workDef = v.(pyObj)
	}
	for _, f := range files {
		if filepath.Base(f) == "_work.json" {
			continue
		}
		f := f
		t.Run(strings.TrimSuffix(filepath.Base(f), ".json"), func(t *testing.T) {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			v, err := pyJSONLoads(string(raw))
			if err != nil {
				t.Fatal(err)
			}
			fx := v.(pyObj)
			if gb, _ := pyObjGet(fx, "golden_base"); gb != true {
				t.Skip("recorded before the fixed golden base: re-record with hook_equivalence.py --record")
			}
			if wo, _ := pyObjGet(fx, "windows_only"); wo == true && runtime.GOOS != "windows" {
				t.Skip("recorded on Windows with paths, CRLF text files or backslashes")
			}
			// The fixed base the recorder used: path-derived values (lengths in
			// archived text and pointers, hashes of file paths) need the same paths.
			base := os.Getenv("TOIDX_GOLDEN_BASE")
			if base == "" {
				base = "/tmp/toidx-golden"
				if runtime.GOOS == "windows" {
					base = `C:\toidx-golden`
				}
			}
			_ = os.RemoveAll(base)
			if err := os.MkdirAll(base, 0o777); err != nil {
				t.Skipf("cannot use the golden base %s: %v", base, err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(base) })
			if r, ok := ptResolveExisting(base); ok {
				base = r
			}
			home, work, plugin := filepath.Join(base, "home"), filepath.Join(base, "work"), filepath.Join(base, "plugin")
			for _, d := range []string{filepath.Join(home, "snap"), work, filepath.Join(plugin, "skills", "token-optimizer", "scripts")} {
				if err := os.MkdirAll(d, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			roots := []goldenRoot{{"home", home}, {"work", work}, {"plugin", plugin}}
			if wf, ok := pyObjGet(workDef, "files"); ok {
				mt, _ := pyObjGet(workDef, "mtime_ns")
				ts := time.Unix(0, goldenInt(mt))
				for _, kv := range wf.(pyObj) {
					data, err := goldenBytes(kv.v, nil)
					if err != nil {
						t.Fatal(err)
					}
					p := filepath.Join(work, kv.k)
					if err := os.WriteFile(p, data, 0o666); err != nil {
						t.Fatal(err)
					}
					_ = os.Chtimes(p, ts, ts)
				}
			}
			pre, _ := pyObjGet(fx, "pre")
			goldenRebuild(t, home, pre.([]any), roots)
			env, _ := pyObjGet(fx, "env")
			goldenEnv(t, home, plugin, env.(pyObj))
			ptPluginRoot = plugin
			defer func() { ptPluginRoot, ptRawPayload = "", nil }()

			payloads, _ := pyObjGet(fx, "payloads")
			stdouts, _ := pyObjGet(fx, "stdouts")
			codes, _ := pyObjGet(fx, "codes")
			expected := goldenStr(fx, "expected_path")
			taken := ""
			for i, pv := range payloads.([]any) {
				data, err := goldenBytes(pv, roots)
				if err != nil {
					t.Fatal(err)
				}
				var out, errb bytes.Buffer
				switch {
				case postToolNoOp(data, time.Now()):
					taken = "posttool"
				case ptNativeTo(data, time.Now(), &out, &errb):
					taken = "posttool-native"
				default:
					taken = "fast"
				}
				last := i == len(payloads.([]any))-1
				if taken == "fast" {
					if !last {
						t.Skipf("call %d goes to Python, so the calls after it cannot be replayed in-process", i+1)
					}
					break
				}
				if c := goldenInt(codes.([]any)[i]); c != 0 {
					t.Errorf("call %d: Python exited %d, the native path exits 0", i+1, c)
				}
				want, _ := goldenBytes(stdouts.([]any)[i], nil)
				if got := goldenMask(out.String(), roots); got != string(want) {
					t.Errorf("call %d stdout:\n  Python: %.800q\n  Go:     %.800q", i+1, want, got)
				}
			}
			if taken != expected {
				t.Fatalf("path %s, the fixture expects %s", taken, expected)
			}
			if taken == "fast" {
				return // handed off: nothing was written
			}
			wantState, _ := pyObjGet(fx, "state")
			got := goldenMaskTree(goldenDumpState(t, home), roots)
			if d := goldenFirstDiff("state", wantState, got); d != "" {
				t.Errorf("dump_state differs at %s", d)
			}
		})
	}
}
