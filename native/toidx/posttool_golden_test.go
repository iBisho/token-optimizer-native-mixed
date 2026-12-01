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
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
	goldenISORe      = regexp.MustCompile(`[0-9]{4}-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9](\.[0-9]+)?([+-][0-9][0-9]:?[0-9][0-9])?`)
	goldenID32Re     = regexp.MustCompile(`[0-9a-f]{32}`)
	goldenCkNameRe   = regexp.MustCompile(`[0-9]{8}-[0-9]{6}-u[0-9a-f]{16}`)
	goldenTripRe     = regexp.MustCompile(`"_cached_ts": [0-9.eE+-]+`)
	goldenCapMsRe    = regexp.MustCompile(`"progressive_capture_ms": [0-9]+`)
	goldenEpochRe    = regexp.MustCompile(`"(_nudge_last_epoch|_nudge_fire_epoch)": [0-9.eE+-]+`)
	goldenAnyEpochRe = regexp.MustCompile(`\b\d{10}\.\d+`)
	goldenInodeRe    = regexp.MustCompile(`"inode": [0-9]+`)
	goldenDeviceRe   = regexp.MustCompile(`"device": [0-9]+`)
	goldenShaRe      = regexp.MustCompile(`"sha": "[^"]*"`)
	goldenBranchRe   = regexp.MustCompile(`"branch": "[^"]*"`)
	goldenGitLineRe  = regexp.MustCompile(`Git: [^\s|]+`)
	goldenISOSpaceRe = regexp.MustCompile(`[0-9]{4}-[0-9][0-9]-[0-9][0-9] [0-9][0-9]:[0-9][0-9]:[0-9][0-9]`)
	goldenFallbackRe = regexp.MustCompile(`fallback-[0-9a-f]{12}`)
	// context_reset_marker.publish's guard stripe: sha256(marker path)[0] & 15
	goldenGuardRe = regexp.MustCompile(`(\.context-reset-guard-)[0-9a-f]$`)
)

type goldenRoot struct{ name, path string }

// The base layout of hook_equivalence.golden_base: <parent>/.golden-run/b<x...>
// with "\a" levels on Windows, padded so len(base) == 120 and, on Windows,
// the JSON-escaped form is 20 characters longer on every machine.
const (
	goldenLen      = 120
	goldenEscExtra = 20
	goldenMarker   = ".toidx-golden-base"
)

var goldenChildren = []string{"plugin", "work", "home"}

var (
	goldenSafeRe = regexp.MustCompile(`^[A-Za-z0-9_.:/\\-]+$`)
	goldenRelRe  = regexp.MustCompile(`^bx*(?:[\\/]a)*$`)
)

func goldenBase(repoRoot string) (parent, base string, err error) {
	if o := os.Getenv("TOIDX_GOLDEN_BASE"); o != "" {
		abs, err := filepath.Abs(o)
		if err != nil {
			return "", "", err
		}
		if r, ok := ptResolveExisting(abs); ok {
			abs = r
		}
		parent = filepath.Join(abs, ".golden-run")
	} else {
		parent = filepath.Join(repoRoot, "native", "toidx", "testdata", ".golden-run")
	}
	sep := string(filepath.Separator)
	prefix := parent + sep + "b"
	if !goldenSafeRe.MatchString(prefix) {
		return "", "", fmt.Errorf("golden base: %q holds characters that quoting or escaping would change", prefix)
	}
	nested := 0
	if sep == `\` {
		nested = goldenEscExtra - strings.Count(prefix, `\`)
		if nested < 0 {
			return "", "", fmt.Errorf("golden base: %q is nested too deeply", prefix)
		}
	}
	fill := goldenLen - len(prefix) - 2*nested
	if fill < 0 {
		return "", "", fmt.Errorf("golden base: %q is longer than %d characters; set TOIDX_GOLDEN_BASE", prefix, goldenLen)
	}
	base = prefix + strings.Repeat("x", fill) + strings.Repeat(sep+"a", nested)
	return parent, base, nil
}

// goldenPrepare creates the base and its marker and empties its known
// children; it never deletes the base itself or anything outside it.
func goldenPrepare(repoRoot string) (string, error) {
	parent, base, err := goldenBase(repoRoot)
	if err != nil {
		return "", err
	}
	if !goldenRelRe.MatchString(base[len(parent)+1:]) || filepath.Base(parent) != ".golden-run" {
		return "", fmt.Errorf("golden base: refusing %s", base)
	}
	if err := os.MkdirAll(base, 0o777); err != nil {
		return "", err
	}
	marker := filepath.Join(base, goldenMarker)
	if !isFileFollow(marker) {
		entries, _ := os.ReadDir(base)
		for _, e := range entries {
			if !ptIn(e.Name(), goldenChildren...) {
				return "", fmt.Errorf("golden base: %s holds files the harness did not create", base)
			}
		}
		if err := os.WriteFile(marker, []byte("created by TestPostToolGolden\n"), 0o666); err != nil {
			return "", err
		}
	}
	for _, c := range goldenChildren {
		if err := goldenRemoveChild(base, c); err != nil {
			return "", err
		}
	}
	return base, nil
}

func goldenRemoveChild(base, name string) error {
	if !ptIn(name, goldenChildren...) || !isFileFollow(filepath.Join(base, goldenMarker)) {
		return fmt.Errorf("golden base: refusing to delete %s", filepath.Join(base, name))
	}
	target := filepath.Join(base, name)
	if st, err := os.Lstat(target); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return os.Remove(target)
	}
	return os.RemoveAll(target)
}

// goldenHashMasks is hook_equivalence.golden_hash_masks.
func goldenHashMasks(work string, names []string) [][2]string {
	set := map[string]bool{"missing.py": true}
	for _, n := range names {
		set[n] = true
	}
	var sorted []string
	for n := range set {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	var out [][2]string
	for _, n := range sorted {
		for _, v := range goldenVariants(filepath.Join(work, n)) {
			sum := sha256.Sum256([]byte(v[0]))
			out = append(out, [2]string{hex.EncodeToString(sum[:]), "<sha256:work" + v[1] + "/" + n + ">"})
		}
	}
	return out
}

func goldenMaskHashes(v any, masks [][2]string) any {
	switch x := v.(type) {
	case string:
		for _, m := range masks {
			x = strings.ReplaceAll(x, m[0], m[1])
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = goldenMaskHashes(e, masks)
		}
		return out
	case pyObj:
		out := make(pyObj, len(x))
		for i, kv := range x {
			out[i] = pyKV{kv.k, goldenMaskHashes(kv.v, masks)}
		}
		return out
	}
	return v
}

// goldenVariants is hook_equivalence.fx_variants: most escaped first (a JSON
// string inside JSON, as in an archived Read response, is <name:json2>).
func goldenVariants(p string) [][2]string {
	esc := func(s string) string {
		d := pyDumps(s, true, false)
		return d[1 : len(d)-1]
	}
	j1 := esc(p)
	j2 := esc(j1)
	j3 := esc(j2)
	return [][2]string{{j3, ":json3"}, {j2, ":json2"}, {j1, ":json"}, {p, ""}, {filepath.ToSlash(p), ":fwd"}}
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

var goldenRelTimeRe = regexp.MustCompile(`<now([-+])(\d+)>`)

// goldenRelTimes is the inverse of hook_equivalence.fx_rel_times: a seeded
// <now-SECONDS> becomes the replay's epoch seconds minus that offset.
func goldenRelTimes(sql string, now time.Time) string {
	base := float64(now.UnixNano()) / 1e9
	return goldenRelTimeRe.ReplaceAllStringFunc(sql, func(m string) string {
		g := goldenRelTimeRe.FindStringSubmatch(m)
		off, _ := strconv.ParseFloat(g[2], 64)
		if g[1] == "+" {
			off = -off
		}
		return strconv.FormatFloat(base-off, 'f', 6, 64)
	})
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
			if err := db.c.Exec(goldenRelTimes(goldenUnmask(goldenStr(o, "sql"), roots), now)); err != nil {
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

// goldenClocks is hook_equivalence's `clocks` mask of a quality cache or a checkpoint.
func goldenClocks(text string) string {
	text = goldenInodeRe.ReplaceAllString(text, `"inode": 0`)
	text = goldenDeviceRe.ReplaceAllString(text, `"device": 0`) // st_dev: a volume serial, per machine
	// the git state of the repo the recorder runs in (HEAD changes with every commit)
	text = goldenShaRe.ReplaceAllString(text, `"sha": "<sha>"`)
	text = goldenBranchRe.ReplaceAllString(text, `"branch": "<branch>"`)
	text = goldenGitLineRe.ReplaceAllString(text, "Git: <git>")
	text = goldenCapMsRe.ReplaceAllString(text, `"progressive_capture_ms": 0`)
	text = goldenEpochRe.ReplaceAllString(text, `"$1": 0`)
	// any other repr(time.time()) (_warn_last_epoch, the cache's own stamps): its length varies
	return goldenAnyEpochRe.ReplaceAllString(text, "0.0")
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
		name = goldenGuardRe.ReplaceAllString(name, "${1}<n>")
		name = goldenCkNameRe.ReplaceAllString(name, "<ts>-u<id>")
		ext := filepath.Ext(rel)
		homeText := func(s string) string {
			s = strings.ReplaceAll(s, strings.Trim(pyDumps(home, true, false), `"`), "<home>")
			return strings.ReplaceAll(s, home, "<home>")
		}
		switch {
		case ext == ".lease" || ext == ".qlease":
			files = append(files, file{name, "<lease>"})
		case filepath.Base(rel) == "cohort_tripwire.json":
			data, _ := os.ReadFile(p)
			files = append(files, file{name, json.Number(strconv.Itoa(len(goldenTripRe.ReplaceAllString(string(data), `"_cached_ts": 0`))))})
		case strings.Contains(rel, "token-optimizer/checkpoints/") && (ext == ".md" || ext == ".json"):
			data, _ := os.ReadFile(p)
			text := strings.ReplaceAll(string(data), "\r\n", "\n")
			text = goldenISORe.ReplaceAllString(homeText(text), "<iso>")
			files = append(files, file{name, goldenClocks(text)})
		case strings.HasPrefix(filepath.Base(rel), "quality-cache-") && ext == ".json":
			data, _ := os.ReadFile(p)
			files = append(files, file{name, json.Number(strconv.Itoa(len(goldenClocks(homeText(string(data))))))})
		case filepath.Base(rel) == "context_reset_at":
			files = append(files, file{name, "<ts>"}) // repr(time.time()), variable length
		case strings.Contains(rel, "tool-archive/") && (ext == ".json" || ext == ".jsonl"):
			data, _ := os.ReadFile(p)
			files = append(files, file{name, goldenISORe.ReplaceAllString(string(data), "<iso>")})
		case ext == ".json" && strings.Contains(filepath.Base(rel), "redact-patterns-status"):
			data, _ := os.ReadFile(p)
			// Path.read_text folds the CRLF a Windows text-mode write made.
			text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), strings.Trim(pyDumps(home, true, false), `"`), "<home>")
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
			if err != nil { // WITHOUT ROWID: primary-key order
				if data, err = db.query(`SELECT * FROM "` + name + `"`); err != nil {
					t.Fatal(err)
				}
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
					if name == "tool_outputs" && col == "output_hash" && v != nil {
						vals[i] = "<hash>" // hook_equivalence.golden_mask_columns
						continue
					}
					switch x := v.(type) {
					case nil:
						vals[i] = nil
					case string:
						if tsCols[col] {
							vals[i] = "<ts>"
						} else {
							vals[i] = goldenISOSpaceRe.ReplaceAllString(goldenISORe.ReplaceAllString(x, "<iso>"), "<iso>")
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
	return path + ":" + goldenDiffWindow(pyDumps(a, false, false), pyDumps(b, false, false))
}

// goldenDiffWindow shows both texts around their first differing byte.
func goldenDiffWindow(a, b string) string {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	from := max(0, i-200)
	cut := func(s string) string {
		if from >= len(s) {
			return ""
		}
		return strings.ToValidUTF8(s[from:min(len(s), i+400)], "?")
	}
	return fmt.Sprintf(" first difference at byte %d of %d / %d (window from byte %d)\n  Python: %q\n  Go:     %q",
		i, len(a), len(b), from, cut(a), cut(b))
}

func TestGoldenRelTimes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	got := goldenRelTimes("VALUES('a',<now-3600>,0),('b',<now+5>,1),('<now-x>',2.5)", now)
	if want := "VALUES('a',1799996400.000000,0),('b',1800000005.000000,1),('<now-x>',2.5)"; got != want {
		t.Errorf("got %s", got)
	}
}

func TestGoldenBaseLayout(t *testing.T) {
	repoRoot, _ := filepath.Abs(filepath.Join("..", ".."))
	if r, ok := ptResolveExisting(repoRoot); ok {
		repoRoot = r
	}
	_, base, err := goldenBase(repoRoot)
	if err != nil {
		t.Skip(err)
	}
	if len(base) != goldenLen {
		t.Errorf("len %d: %s", len(base), base)
	}
	if runtime.GOOS == "windows" && strings.Count(base, `\`) != goldenEscExtra {
		t.Errorf("escaped extra %d", strings.Count(base, `\`))
	}
	if err := goldenRemoveChild(t.TempDir(), "home"); err == nil {
		t.Error("removal without the marker must be refused")
	}
	if err := goldenRemoveChild(base, ".."); err == nil {
		t.Error("removal of an unknown child must be refused")
	}
}

func TestPostToolGolden(t *testing.T) {
	goldenDir := goldenDir
	if o := os.Getenv("TOIDX_GOLDEN_FIXTURES"); o != "" {
		goldenDir = o // a freshly recorded set (e.g. a CI artifact) without touching testdata
	}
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
			if gb, _ := pyObjGet(fx, "golden_base"); gb != json.Number("2") {
				t.Skip("recorded with an older base layout: re-record with hook_equivalence.py --record")
			}
			if wo, _ := pyObjGet(fx, "windows_only"); wo == true && runtime.GOOS != "windows" {
				t.Skip("recorded on Windows with paths, CRLF text files or backslashes")
			}
			base, err := goldenPrepare(repoRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				for _, c := range goldenChildren {
					_ = goldenRemoveChild(base, c)
				}
			})
			home, work, plugin := filepath.Join(base, "home"), filepath.Join(base, "work"), filepath.Join(base, "plugin")
			for _, d := range []string{filepath.Join(home, "snap"), work, filepath.Join(plugin, "skills", "token-optimizer", "scripts")} {
				if err := os.MkdirAll(d, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			// The quality tick resolves measure.py under the plugin root (self-heal,
			// daemon pulse); only its path matters, never its contents.
			if err := os.WriteFile(filepath.Join(plugin, "skills", "token-optimizer", "scripts", "measure.py"), nil, 0o666); err != nil {
				t.Fatal(err)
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
					t.Logf("call %d handed off: %s", i+1, ptHandOffReason("(no reason noted)"))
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
					t.Errorf("call %d stdout:%s", i+1, goldenDiffWindow(string(want), got))
				}
			}
			if taken != expected {
				t.Fatalf("path %s, the fixture expects %s", taken, expected)
			}
			if taken == "fast" {
				return // handed off: nothing was written
			}
			wantState, _ := pyObjGet(fx, "state")
			var workNames []string
			if wf, ok := pyObjGet(workDef, "files"); ok {
				for _, kv := range wf.(pyObj) {
					workNames = append(workNames, kv.k)
				}
			}
			got := goldenMaskHashes(goldenMaskTree(goldenDumpState(t, home), roots), goldenHashMasks(work, workNames))
			if d := goldenFirstDiff("state", wantState, got); d != "" {
				t.Errorf("dump_state differs at %s", d)
			}
		})
	}
}
