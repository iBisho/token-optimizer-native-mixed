package main

// ch_hint.go: SubagentStart code-map hint (skills/token-optimizer/scripts/
// codemap_hint.py, hooks.json: `run.py ...codemap_hint.py` on SubagentStart)
// in Go.
//
// The hook prints either nothing or one JSON line
//
//	{"hookSpecificOutput": {"hookEventName": "SubagentStart", "additionalContext": "[Token Optimizer] Code map: ..."}}
//
// and exits 0. It is silent unless TOKEN_OPTIMIZER_CODEMAP_HINT / v5_codemap_hint
// is on (default off), the agent type explores code, the cwd is a project
// directory with Python/JS/TS sources, a complete code-map index exists for
// its root, and this (session, agent) pair has not been hinted yet. The one
// write is the empty marker <snap>/codemap/hint-<sha256(sid[:agent])> (plus
// the removal of markers older than a week).
//
// The SessionStart runner shares chSessionText (session_text() in Python).
//
// Hand-offs (reason in codemap-handoffs-<day>.log): a cwd or home this port
// cannot resolve exactly, a project tree of more than 400 entries whose code
// probe depends on the OS's listing order, a missing or incomplete index (the
// hook then starts a detached `codemap.py refresh`), a corrupt index, links in
// the probed tree, a changed Python module (chPins).

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	chScriptRel   = "skills/token-optimizer/scripts/codemap_hint.py"
	chStdinCap    = 1_048_576
	chProbeMax    = 400 // PROBE_MAX_ENTRIES
	chLockFreshS  = 300.0
	chHintMaxAgeS = 7 * 86400
	chSchema      = "2" // codemap_index.SCHEMA_VERSION
)

var chSkipAgents = map[string]bool{"statusline-setup": true, "claude-code-guide": true, "web-fetch": true}

// codemap_index.SKIP_DIRS
var chSkipDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true, "node_modules": true, "__pycache__": true, ".venv": true, "venv": true,
	"env": true, ".tox": true, ".nox": true, ".mypy_cache": true, ".pytest_cache": true, ".ruff_cache": true,
	"dist": true, "build": true, "out": true, "target": true, ".next": true, ".nuxt": true, "coverage": true,
	"site-packages": true, "vendor": true, "bower_components": true, ".cache": true, ".idea": true, ".vscode": true,
	".gradle": true, "Pods": true,
}

// codemap_index.ROOT_MARKERS
var chRootMarkers = []string{".git", "pyproject.toml", "package.json", "setup.py", "setup.cfg", "go.mod", "Cargo.toml"}

// codemap_index.SUPPORTED_SUFFIXES
var chSuffixes = map[string]bool{".py": true, ".js": true, ".jsx": true, ".ts": true, ".tsx": true, ".mjs": true,
	".cjs": true, ".mts": true, ".cts": true}

var chPins = []struct{ rel, blob string }{
	{"hooks/module_runner.py", "0a85e520db5d6d152189b570df46176f2eb18162"},
	{"skills/token-optimizer/scripts/codemap_hint.py", "f27c986377169c8d3926080f0334466df1bde0c0"},
	{"skills/token-optimizer/scripts/codemap_index.py", "06a3aac783ce3b06b0bc2ea99e9cf59ffe1b5b4a"},
	{"skills/token-optimizer/scripts/hook_io.py", "b26f3b1d2b36828f3d88cefb11b69c9d33a70ee6"},
	{"skills/token-optimizer/scripts/plugin_env.py", "2c58ced1fb7dff76e3010dfde2fb95cf579912d4"},
	{"skills/token-optimizer/scripts/runtime_env.py", "c955e317e4ad7112b06820fedfcffe4454d2cf52"},
	{"skills/token-optimizer/scripts/structure_map.py", "08487422d10b583c2bc05b2334df5b19c168a5d8"},
}

func chEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == chScriptRel && len(scriptArgs) == 0
}

// runCodemap replaces the planFast spawn for codemap_hint.py.
func runCodemap(interp string, plan hookPlan, _ []string) int {
	now := time.Now()
	if rgSwitchOff("CODEMAP") {
		return rgPython("codemap", "switch_off", interp, plan, nil, now)
	}
	in := rgNativeStdin(chStdinCap)
	if in == nil {
		return rgPython("codemap", "no_stdin", interp, plan, nil, now)
	}
	ptPluginRoot = plan.root
	ptWhy = ""
	switch {
	case !in.eof:
		return rgPython("codemap", "stdin", interp, plan, in, now)
	case !pinsMatch(plan.root, chPins):
		return rgPython("codemap", "pins", interp, plan, in, now)
	}
	if rgSafe(func() bool { return chNativeTo(in.buf, interp, now, ptTextStdout(os.Stdout)) }) {
		hookTrace("codemap-native")
		return 0
	}
	return rgPython("codemap", ptHandOffReason("plan"), interp, plan, in, now)
}

// chNativeTo answers one payload; false = hand off (nothing was written).
func chNativeTo(data []byte, interp string, now time.Time, stdout io.Writer) bool {
	in, ok := ptParsePayload(data)
	if !ok {
		ptHandOff("payload")
		return false
	}
	text, run, ok := chPlan(in, interp, now)
	if !ok {
		return false
	}
	if run != nil {
		text = run() // the marker: only the call that creates it prints
	}
	if text == "" {
		return true
	}
	out := pyDumps(pyObj{{"hookSpecificOutput", pyObj{
		{"hookEventName", "SubagentStart"},
		{"additionalContext", text},
	}}}, true, false)
	_, _ = io.WriteString(stdout, out+"\n")
	return true
}

// chPlan is subagent_payload(hook_input) up to its output: the hint text when
// nothing has to be written, or run, which creates the marker and returns the
// text (or "" when the marker already exists). ok=false hands off.
func chPlan(in map[string]any, interp string, now time.Time) (text string, run func() string, ok bool) {
	if len(in) == 0 {
		return "", nil, true
	}
	agentType, exact := pyStrOrEmpty(in, "agent_type")
	if !exact {
		ptHandOff("payload")
		return "", nil, false
	}
	if chSkipAgents[agentType] {
		return "", nil, true
	}
	return chSessionPlan(in, interp, now)
}

// chSessionPlan is session_text(hook_input) (SessionStart shares it).
func chSessionPlan(in map[string]any, interp string, now time.Time) (string, func() string, bool) {
	if !ptLocalHost() {
		ptHandOff("not_local")
		return "", nil, false
	}
	enabled, ok := chHintEnabled()
	if !ok {
		ptHandOff("flags")
		return "", nil, false
	}
	if !enabled {
		return "", nil, true
	}
	cwd, exact := pyStrOrEmpty(in, "cwd")
	if !exact {
		ptHandOff("payload")
		return "", nil, false
	}
	root, found, ok := chProjectRoot(cwd)
	if !ok {
		return "", nil, false
	}
	if !found {
		return "", nil, true
	}
	snap, ok := ptSnapshotDir()
	if !ok {
		ptHandOff("snap_dir")
		return "", nil, false
	}
	sum := sha256.Sum256([]byte(root))
	dbDir := filepath.Join(snap, "codemap")
	db := filepath.Join(dbDir, hex.EncodeToString(sum[:])[:16]+"-bounded-v1.db")
	complete, ok := chIndexComplete(db)
	if !ok {
		return "", nil, false
	}
	if !complete {
		// warm_index: a fresh .building lock means a build is running (no hint);
		// otherwise it starts a detached build, which hands off.
		lock := strings.TrimSuffix(db, ".db") + ".building"
		if st, err := os.Stat(lock); err == nil && now.Sub(st.ModTime()).Seconds() < chLockFreshS {
			return "", nil, true
		}
		ptHandOff("index_build")
		return "", nil, false
	}
	sid, exact := pyStrOrEmpty(in, "session_id")
	if !exact {
		ptHandOff("payload")
		return "", nil, false
	}
	if sid == "" {
		return "", nil, true
	}
	agentID, exact := pyStrOrEmpty(in, "agent_id")
	if !exact {
		ptHandOff("payload")
		return "", nil, false
	}
	if agentID != "" {
		sid += ":" + agentID
	}
	hint, ok := chHintText(db, interp)
	if !ok {
		return "", nil, false
	}
	sh := sha256.Sum256([]byte(sid))
	marker := filepath.Join(dbDir, "hint-"+hex.EncodeToString(sh[:]))
	return "", func() string {
		chCleanHints(dbDir, now)
		f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		if err != nil {
			return "" // FileExistsError (or any OSError): no hint
		}
		_ = f.Close()
		return hint
	}, true
}

// chHintEnabled is codemap_index.codemap_hint_enabled().
func chHintEnabled() (bool, bool) {
	on, ok := ptV5Flag("v5_codemap", "TOKEN_OPTIMIZER_CODEMAP", true)
	if !ok || !on {
		return false, ok
	}
	return ptV5Flag("v5_codemap_hint", "TOKEN_OPTIMIZER_CODEMAP_HINT", false)
}

// chProjectRoot is _project_root(cwd): the root, whether there is one (a code
// project), and whether this port is sure.
func chProjectRoot(cwd string) (string, bool, bool) {
	if cwd == "" {
		return "", false, true
	}
	if strings.HasPrefix(cwd, "~") || !filepath.IsAbs(cwd) {
		ptHandOff("cwd")
		return "", false, false
	}
	st, err := os.Stat(cwd)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, true // not a directory
		}
		ptHandOff("cwd")
		return "", false, false
	}
	if !st.IsDir() {
		return "", false, true
	}
	p, ok := ptResolveExisting(cwd)
	if !ok {
		ptHandOff("cwd")
		return "", false, false
	}
	homeRaw, ok := ptHome()
	if !ok {
		ptHandOff("home")
		return "", false, false
	}
	home, ok := ptResolveExisting(homeRaw)
	if !ok {
		ptHandOff("home")
		return "", false, false
	}
	if samePath(p, home) || filepath.Dir(p) == p {
		return "", false, true
	}
	// find_project_root
	root := p
	cur := p
	for i := 0; i < 40; i++ {
		if samePath(cur, home) || filepath.Dir(cur) == cur {
			break
		}
		for _, m := range chRootMarkers {
			if _, err := os.Stat(filepath.Join(cur, m)); err == nil {
				root = cur
				goto rooted
			}
		}
		cur = filepath.Dir(cur)
	}
rooted:
	has, sure := chHasCode(root)
	if !sure {
		ptHandOff("probe")
		return "", false, false
	}
	return root, has, true
}

// chHasCode is _has_code(root) (os.walk, 400 entries, 0.25 s). The listing
// order of os.walk is the file system's, so only a tree that is read to its
// end within the limit, or a decision made by the root directory alone, is
// answered here.
func chHasCode(root string) (found, sure bool) {
	seen := 0
	anyCode := false
	var walk func(dir string, top bool) (rootDecided, ok bool)
	walk = func(dir string, top bool) (bool, bool) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false, true // os.walk ignores an unreadable directory
		}
		var dirs []string
		var files []string
		for _, e := range entries {
			if e.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				return false, false
			}
			if e.IsDir() {
				if !chSkipDirs[e.Name()] && !strings.HasPrefix(e.Name(), ".") {
					dirs = append(dirs, e.Name())
				}
			} else {
				files = append(files, e.Name())
			}
		}
		seen += 1 + len(dirs)
		code := false
		for _, fn := range files {
			seen++
			if chSupported(fn) {
				code = true
			}
		}
		if top && code {
			anyCode = true
			return true, true // the root's own files come first: True whatever the count
		}
		if top && seen > chProbeMax {
			return true, true // False, decided by the root alone
		}
		anyCode = anyCode || code
		if seen > chProbeMax {
			return false, false // below the root the walk order decides
		}
		for _, d := range dirs {
			if decided, ok := walk(filepath.Join(dir, d), false); !ok {
				return false, false
			} else if decided {
				return true, true
			}
		}
		return false, true
	}
	decided, ok := walk(root, true)
	if !ok {
		return false, false
	}
	_ = decided // true: the root's own files or count decided; false: the whole tree fits in the limit
	return anyCode, true
}

// chSupported: Path(fn).suffix.lower() in SUPPORTED_SUFFIXES.
func chSupported(name string) bool {
	i := strings.LastIndex(name, ".")
	if i <= 0 || i == len(name)-1 {
		return false
	}
	ext := name[i:]
	for _, r := range ext {
		if r > 0x7e {
			return false
		}
	}
	return chSuffixes[strings.ToLower(ext)]
}

// chIndexComplete is the existing-index test of warm_index: the index file is
// complete and of this schema. A missing file is "not complete"; a database
// that cannot be read hands off.
func chIndexComplete(db string) (complete, ok bool) {
	if _, err := os.Stat(db); err != nil {
		if os.IsNotExist(err) {
			return false, true
		}
		ptHandOff("index_stat")
		return false, false
	}
	conn, opened := pyConnectRO(db, time.Second)
	if !opened {
		ptHandOff("index_open")
		return false, false
	}
	defer conn.close()
	row, err := conn.queryRow("SELECT v FROM meta WHERE k='complete' AND (SELECT v FROM meta WHERE k='schema')=?", chSchema)
	if err != nil {
		ptHandOff("index_query")
		return false, false
	}
	if row == nil {
		return false, true
	}
	v, _ := row[0].(string)
	return v == "1", true
}

var chShlexUnsafe = regexp.MustCompile(`[^A-Za-z0-9_@%+=:,./-]`)

// chShlexQuote is shlex.quote.
func chShlexQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !chShlexUnsafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// chHintText is hint_text(root): "" when the index lists no file.
func chHintText(db, interp string) (string, bool) {
	dir, ok := ptResolveExisting(filepath.Join(ptPluginRoot, "skills", "token-optimizer", "scripts"))
	if !ok || interp == "" {
		ptHandOff("script_path")
		return "", false
	}
	conn, opened := pyConnectRO(db, time.Second)
	if !opened {
		ptHandOff("index_open")
		return "", false
	}
	defer conn.close()
	row, err := conn.queryRow("SELECT path FROM files ORDER BY path LIMIT 1")
	if err != nil {
		ptHandOff("index_query")
		return "", false
	}
	if row == nil {
		return "", true
	}
	path, isStr := row[0].(string)
	if !isStr {
		ptHandOff("index_row")
		return "", false
	}
	script := chShlexQuote(filepath.Join(dir, "codemap.py"))
	return "[Token Optimizer] Code map: inspect a file with `" + chShlexQuote(interp) + " " + script +
		" outline " + chShlexQuote(path) + "`.", true
}

// chCleanHints removes hint-* markers untouched for a week.
func chCleanHints(dir string, now time.Time) {
	matches, _ := filepath.Glob(filepath.Join(dir, "hint-*"))
	for _, m := range matches {
		if st, err := os.Stat(m); err == nil && now.Sub(st.ModTime()).Seconds() > chHintMaxAgeS {
			_ = os.Remove(m)
		}
	}
}
