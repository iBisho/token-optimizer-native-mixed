package main

// pt_detect.go: bash_compress slice 2, the command classifiers:
// bash_compress._detect_pattern (with command_compress_extra.detect_pattern),
// build_output_compress.classify / _command_eligible_for_shape_fallback, and
// post_run_classify._split_statements / unsafe_compound_output (the
// mixed-output gate). ok=false = "this port is not sure": hand off.

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

// ptCommandFiltersInPlay: command_filters could load user TOML filters
// (TOKEN_OPTIMIZER_COMMAND_FILTERS, or command-filters.toml in the user or
// plugin-data config dir). Conservative: any doubt -> true.
func ptCommandFiltersInPlay() bool {
	if os.Getenv("TOKEN_OPTIMIZER_COMMAND_FILTERS") != "" {
		return true
	}
	home, ok := ptClaudeHome()
	if !ok {
		return true
	}
	paths := []string{filepath.Join(home, "token-optimizer", "command-filters.toml")}
	pd, ok := ptPluginDataDir()
	if !ok {
		return true
	}
	if pd != "" {
		paths = append(paths, filepath.Join(pd, "config", "command-filters.toml"))
	}
	for _, p := range paths {
		if rdPathMayExist(p) {
			return true
		}
	}
	return false
}

var ptGitLogShapeFlags = []string{"--oneline", "--format", "--pretty", "--porcelain", "--null",
	"--name-status", "--name-only", "--numstat", "--stat", "--shortstat",
	"--dirstat", "--summary", "--patch", "--graph", "--raw", "--cc",
	"--diff", "--show-signature", "--abbrev-commit", "--walk-reflogs",
	"--left-right", "--cherry", "-L"}

var ptFindRawArgs = map[string]bool{"-print0": true, "-printf": true, "-exec": true, "-execdir": true,
	"-ok": true, "-okdir": true, "-delete": true, "-ls": true, "-fls": true}

func ptHasPrefixAny(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func ptIn(s string, set ...string) bool {
	for _, x := range set {
		if s == x {
			return true
		}
	}
	return false
}

// ptDetectPattern is bash_compress._detect_pattern(command) with no user
// filters (callers check ptCommandFiltersInPlay). "" = None.
func ptDetectPattern(command string) (string, bool) {
	toks, err := ptShlexSplit(command)
	if err != nil {
		return "", true
	}
	if len(toks) == 0 {
		return "", true
	}
	hasPipe, hasPipeAmp, inToken := false, false, false
	for _, t := range toks {
		switch {
		case t == "|":
			hasPipe = true
		case t == "|&":
			hasPipeAmp = true
		case strings.Contains(t, "|"):
			inToken = true
		}
	}
	if hasPipeAmp || (!hasPipe && inToken) {
		// `|&` is a pipe too, and `f|sed` is one when written without spaces:
		// re-tokenize with punctuation split off (quoted `|` stays inside its
		// token).
		punct, err := ptShlexPunct(command)
		if err != nil {
			return "", true // ValueError: None
		}
		pipes := false
		for _, t := range punct {
			if t == "|" || t == "|&" {
				pipes = true
			}
		}
		if pipes {
			for i, t := range punct {
				if t == "|&" {
					punct[i] = "|"
				}
			}
			toks = punct
		}
	}
	return ptDetectTokens(toks)
}

// ptDetectTokens is the rest of _detect_pattern for tokens (a pipeline's
// stages come here without the re-tokenizing: Python re-quotes a stage with
// shlex.quote first, so a `|` left inside a token is quoted and never splits).
func ptDetectTokens(tokens []string) (string, bool) {
	if len(tokens) == 0 {
		return "", true
	}
	hasPipe := false
	for _, t := range tokens {
		if t == "|" {
			hasPipe = true
		}
		if t == "|&" {
			ptHandOff("bash_pipe_in_token")
			return "", false // a quoted `|&` word in a stage: Python's re-tokenizing reads it as a pipe
		}
	}
	if hasPipe {
		var stages [][]string
		cur := []string{}
		for _, t := range tokens {
			if t == "|" {
				stages = append(stages, cur)
				cur = []string{}
			} else {
				cur = append(cur, t)
			}
		}
		stages = append(stages, cur)
		first, last := stages[0], stages[len(stages)-1]
		stageName := func(st []string) string {
			for _, t := range st {
				if !strings.Contains(t, "=") {
					return t
				}
			}
			return ""
		}
		trimmer := func(n string) bool { return n == "head" || n == "tail" || n == "sort" }
		var firstP string
		if len(first) > 0 {
			p, ok := ptDetectTokens(first)
			if !ok {
				return "", false
			}
			firstP = p
		}
		if firstP == "find" || firstP == "git_log" {
			all := true
			for _, st := range stages[1:] {
				if !trimmer(stageName(st)) {
					all = false
					break
				}
			}
			if all {
				return firstP, true
			}
		}
		for i, st := range [][]string{last, first} {
			if len(st) == 0 {
				continue
			}
			p, ok := ptDetectTokens(st)
			if !ok {
				return "", false
			}
			if p == "" {
				continue
			}
			if i == 1 && (p == "find" || p == "git_log") {
				for _, later := range stages[1:] {
					if !trimmer(stageName(later)) {
						if strings.HasPrefix(p, "find") {
							return "find_raw", true
						}
						return "git_log_basic", true
					}
				}
			}
			return p, true
		}
		return "", true
	}
	start := 0
	for start < len(tokens) && strings.Contains(tokens[start], "=") {
		start++
	}
	if start >= len(tokens) {
		return "", true
	}
	cmd := tokens[start]
	sub := ""
	if start+1 < len(tokens) {
		sub = tokens[start+1]
	}
	third := func() string {
		if start+2 < len(tokens) {
			return tokens[start+2]
		}
		return ""
	}
	rest := tokens[start+1:]
	switch {
	case cmd == "git":
		switch sub {
		case "status":
			for _, a := range tokens[start+2:] {
				if strings.HasPrefix(a, "--porcelain") || strings.HasPrefix(a, "--short") {
					return "", true
				}
				if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "sz") {
					return "", true
				}
			}
			return "git_status", true
		case "log":
			for _, a := range tokens[start+2:] {
				if a == "--" {
					break
				}
				if ptHasPrefixAny(a, ptGitLogShapeFlags) || ptIn(a, "-p", "-u", "-z", "-c", "-m", "-s") {
					return "git_log_basic", true
				}
				if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "zpuc") {
					return "git_log_basic", true
				}
			}
			return "git_log", true
		case "diff", "show":
			return "git_diff", true
		case "branch":
			return "list", true
		}
	case ptIn(cmd, "pytest", "py.test") || (ptIn(cmd, "python", "python3") && sub == "-m" && third() == "pytest"):
		return "pytest", true
	case ptIn(cmd, "jest", "vitest") || (cmd == "npx" && ptIn(sub, "jest", "vitest")):
		return "jest", true
	case cmd == "rspec":
		return "pytest", true
	case cmd == "mocha" || (cmd == "npx" && sub == "mocha"):
		return "pytest", true
	case cmd == "karma" || (cmd == "npx" && sub == "karma"):
		return "pytest", true
	case cmd == "cypress" && sub == "run", cmd == "npx" && sub == "cypress":
		return "pytest", true
	case cmd == "playwright" && sub == "test", cmd == "npx" && sub == "playwright":
		return "pytest", true
	case (ptIn(cmd, "go", "cargo") && sub == "test") || (cmd == "node" && ptNodeTest(rest)):
		return "pytest", true
	case ptIn(cmd, "python", "python3") && sub == "-m" && third() == "unittest":
		return "pytest", true
	case ptIn(cmd, "tox", "nox", "nox-sessions"):
		return "pytest", true
	case ptIn(cmd, "gradle", "gradlew", "./gradlew") && sub == "test", cmd == "mvn" && sub == "test",
		cmd == "deno" && sub == "test", cmd == "bun" && sub == "test":
		return "pytest", true
	case cmd == "ava" || (cmd == "npx" && sub == "ava"):
		return "pytest", true
	case cmd == "npm" && ptIn(sub, "install", "ci"):
		return "npm_install", true
	case cmd == "npm" && sub == "test":
		return "pytest", true
	case ptIn(cmd, "pip", "pip3") && sub == "install":
		return "npm_install", true
	case cmd == "cargo" && sub == "build":
		return "npm_install", true
	case cmd == "find":
		for _, a := range rest {
			if ptFindRawArgs[a] || strings.HasPrefix(a, "-fprint") {
				return "find_raw", true
			}
		}
		return "find", true
	case cmd == "ls":
		return "ls", true
	case ptIn(cmd, "eslint", "flake8", "pylint", "shellcheck", "rubocop"),
		cmd == "ruff" && sub == "check", cmd == "biome" && sub == "lint", cmd == "golangci-lint" && sub == "run":
		return "lint", true
	case ptIn(cmd, "tail", "journalctl"):
		return "logs", true
	case cmd == "tree":
		return "tree", true
	case cmd == "docker" && ptIn(sub, "build", "pull"):
		return "progress", true
	case ptIn(cmd, "tsc", "webpack", "esbuild"), ptIn(cmd, "vite", "next") && sub == "build", cmd == "go" && sub == "build":
		return "build", true
	case ptIn(cmd, "pip", "pip3") && sub == "list", cmd == "npm" && sub == "ls", cmd == "pnpm" && sub == "list",
		cmd == "docker" && sub == "ps", cmd == "brew" && sub == "list":
		return "list", true
	case cmd == "sqlite3":
		return "sqlite3", true
	case ptIn(cmd, "wc", "du", "df"):
		return "disk_stats", true
	case cmd == "printenv":
		return "list", true
	case cmd == "docker" && ptIn(sub, "exec", "logs", "inspect"):
		if sub == "logs" {
			return "logs", true
		}
		return "docker_output", true
	case cmd == "kubectl" && ptIn(sub, "get", "describe", "logs"):
		if sub == "logs" {
			return "logs", true
		}
		return "k8s", true
	case cmd == "kubectl" && ptIn(sub, "top", "events"):
		return "k8s", true
	case ptIn(cmd, "gcloud", "aws", "az"):
		return "cloud_cli", true
	case ptIn(cmd, "jq", "yq"):
		return "json", true
	case ptIn(cmd, "python", "python3") && sub == "-m" && third() == "json.tool":
		return "json", true
	case ptIn(cmd, "csvtool", "mlr", "csvcut"):
		return "csv", true
	case ptIn(cmd, "node", "deno", "bun") && ptAnyContains(rest, ".json"):
		return "json", true
	case ptIn(cmd, "grep", "rg", "ag", "ack"):
		return "search_results", true
	}
	return ptExtraDetect(tokens), true
}

func ptAnyContains(toks []string, sub string) bool {
	for _, t := range toks {
		if strings.Contains(t, sub) {
			return true
		}
	}
	return false
}

// ptNodeTest: the first argument that is "--test", "--" or not a flag is "--test".
func ptNodeTest(args []string) bool {
	for _, t := range args {
		if t == "--test" || t == "--" || !strings.HasPrefix(t, "-") {
			return t == "--test"
		}
	}
	return false
}

// ptExtractPrimaryTokens is command_compress_extra._extract_primary_tokens
// on already split tokens.
func ptExtractPrimaryTokens(tokens []string) []string {
	var stage []string
	for _, t := range tokens {
		if ptIn(t, "|", "|&", "&&", "||", ";") {
			break
		}
		stage = append(stage, t)
	}
	i := 0
	if i < len(stage) && stage[i] == "env" {
		i++
	}
	for i < len(stage) && strings.Contains(stage[i], "=") && !strings.HasPrefix(stage[i], "-") {
		i++
	}
	return stage[i:]
}

func ptBase(t string) string {
	if i := strings.LastIndex(t, "/"); i >= 0 {
		return t[i+1:]
	}
	return t
}

// ptExtraDetect is command_compress_extra.detect_pattern ("" = None).
func ptExtraDetect(all []string) string {
	toks := ptExtractPrimaryTokens(all)
	if len(toks) == 0 {
		return ""
	}
	at := func(i int) string {
		if i < len(toks) {
			return toks[i]
		}
		return ""
	}
	cmd, sub, sub2 := ptBase(toks[0]), at(1), at(2)
	switch {
	case cmd == "git":
		j := 1
		for j < len(toks) && strings.HasPrefix(toks[j], "-") {
			if ptIn(toks[j], "-C", "-c", "--git-dir", "--work-tree") {
				j += 2
			} else {
				j++
			}
		}
		switch at(j) {
		case "grep":
			return "search_results"
		case "ls-files", "ls-tree":
			return "git_ls"
		}
		return ""
	case cmd == "gh":
		if sub == "run" && sub2 == "view" {
			for _, t := range toks[min(3, len(toks)):] {
				if t == "--log" || t == "--log-failed" {
					return "gh_run_log"
				}
			}
			return ""
		}
		if ptIn(sub, "run", "pr", "issue", "workflow", "release") && sub2 == "list" {
			return "gh_list"
		}
		return ""
	case ptIn(cmd, "terraform", "tofu") && sub == "plan":
		return "terraform_plan"
	case cmd == "mypy":
		return "mypy"
	case ptIn(cmd, "pnpm", "yarn") && ptIn(sub, "install", "add", "upgrade", "up"),
		ptIn(cmd, "pip", "pip3") && sub == "install",
		cmd == "uv" && sub == "pip" && sub2 == "install", cmd == "uv" && sub == "sync",
		cmd == "brew" && ptIn(sub, "install", "upgrade", "reinstall", "update"):
		return "pkg_install"
	}
	return ""
}

var ptBuildTestCommands = map[string][]string{
	"gcc": nil, "g++": nil, "cc": nil, "clang": nil, "clang++": nil, "rustc": nil,
	"make": nil, "cmake": nil, "ninja": nil,
	"cargo":   {"build", "test", "check", "run", "clippy", "bench", "fmt", "doc", "install"},
	"go":      {"build", "test", "vet", "bench", "doc"},
	"npm":     {"test", "run", "install", "ci", "build", "lint", "start", "exec"},
	"yarn":    {"test", "build", "install", "lint", "start", "run", "exec"},
	"pnpm":    {"test", "build", "install", "lint", "start", "run", "exec"},
	"npx":     nil,
	"tsc":     nil,
	"webpack": nil, "esbuild": nil, "vite": nil, "next": nil, "rollup": nil,
	"mvn": nil, "gradle": nil, "gradlew": nil,
	"dotnet": {"build", "test", "publish", "restore", "run", "format", "vet"},
	"swift":  {"build", "test", "run", "package"},
	"eslint": nil, "ruff": nil, "mypy": nil,
	"pytest": nil, "py.test": nil, "tox": nil, "nox": nil,
	"rspec": nil, "rake": nil,
	"pip":            {"install", "wheel", "download"},
	"pip3":           {"install", "wheel", "download"},
	"uv":             {"run", "sync", "pip"},
	"brew":           {"install", "upgrade", "reinstall", "update"},
	"terraform":      {"plan", "apply", "init", "validate"},
	"tofu":           {"plan", "apply", "init", "validate"},
	"valgrind":       nil,
	"gdb":            {"-batch"},
	"ctest":          nil,
	"docker":         {"build", "compose"},
	"docker-compose": {"build", "up"},
}

// ptCmdStart skips a leading "env" and K=V words (not flags).
func ptCmdStart(tokens []string) int {
	i := 0
	if len(tokens) > 0 && tokens[0] == "env" {
		i++
	}
	for i < len(tokens) && strings.Contains(tokens[i], "=") && !strings.HasPrefix(tokens[i], "-") {
		i++
	}
	return i
}

// ptBuildClassify is build_output_compress.classify.
func ptBuildClassify(command string) bool {
	tokens, err := ptShlexSplit(command)
	if err != nil || len(tokens) == 0 {
		return false
	}
	start := ptCmdStart(tokens)
	if start >= len(tokens) {
		return false
	}
	cmd := ptBase(tokens[start])
	sub := ""
	if start+1 < len(tokens) {
		sub = tokens[start+1]
	}
	if strings.HasPrefix(cmd, "python") {
		if sub == "-m" {
			return start+2 < len(tokens)
		}
		return sub != "" && !strings.HasPrefix(sub, "-") && strings.HasSuffix(sub, ".py")
	}
	if cmd == "node" {
		return ptNodeTest(tokens[start+1:])
	}
	subs, known := ptBuildTestCommands[cmd]
	if !known {
		return false
	}
	if subs == nil {
		return true
	}
	if ptIn(sub, subs...) {
		return true
	}
	return (cmd == "npm" || cmd == "yarn" || cmd == "pnpm") && sub == "run" || cmd == "npx"
}

var ptShapeKeywords = map[string]bool{}

func init() {
	for _, k := range strings.Fields("build test compile check lint make run bench ci clean install pack bundle dist fmt vet " +
		"clippy tsc eslint ruff mypy pytest cargo go npm yarn pnpm mvn gradle cmake ninja gcc g++ cc clang rustc dotnet " +
		"swift rspec rake tox nox webpack vite rollup esbuild next pip pip3 brew terraform tofu") {
		ptShapeKeywords[k] = true
	}
}

// ptShapeEligible is build_output_compress._command_eligible_for_shape_fallback;
// ok=false when str.lower() / re.split on Unicode might differ.
func ptShapeEligible(command string) (bool, bool) {
	tokens, err := ptShlexSplit(command)
	if err != nil || len(tokens) == 0 {
		return false, true
	}
	start := ptCmdStart(tokens)
	if start >= len(tokens) {
		return false, true
	}
	cmd := ptBase(tokens[start])
	for _, ext := range []string{".sh", ".py", ".bash", ".zsh"} {
		cmd = strings.TrimSuffix(cmd, ext) // each suffix stripped once, in order
	}
	if !ptASCII(cmd) {
		return false, false
	}
	parts := strings.FieldsFunc(strings.ToLower(cmd), func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' || r == '\v'
	})
	for _, p := range parts {
		if ptShapeKeywords[p] {
			return true, true
		}
	}
	return false, true
}

// ptSplitStatements is post_run_classify._split_statements; ok=false = None.
func ptSplitStatements(command string) ([]string, bool) {
	rs := []rune(command)
	n := len(rs)
	has := func(i int, s string) bool { return i+len(s) <= n && string(rs[i:i+len(s)]) == s }
	var out []string
	var cur []string // pieces as Python appends them (chars or 2-char escapes)
	quote := rune(0)
	join := func() string { return strings.Join(cur, "") }
	for i := 0; i < n; {
		ch := rs[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < n {
				cur = append(cur, string(rs[i:i+2]))
				i += 2
				continue
			}
			if ch == quote {
				quote = 0
			} else if quote == '"' && (ch == '`' || has(i, "$(")) {
				return nil, false
			}
			cur = append(cur, string(ch))
			i++
			continue
		}
		switch {
		case ch == '\\':
			if i+1 < n && rs[i+1] == '\n' {
				i += 2
				continue
			}
			cur = append(cur, string(rs[i:min(i+2, n)]))
			i += 2
			continue
		case ch == '\'' || ch == '"':
			quote = ch
			cur = append(cur, string(ch))
			i++
			continue
		case ch == '#' && (len(cur) == 0 || ptLastIsSpace(cur[len(cur)-1])):
			for i < n && rs[i] != '\n' {
				i++
			}
			continue
		case ch == '`' || has(i, "$(") || has(i, "<<"):
			return nil, false
		case strings.ContainsRune("(){}", ch):
			return nil, false
		case has(i, "||"):
			return nil, false
		case has(i, "&&"):
			out = append(out, join())
			cur = nil
			i += 2
			continue
		case ch == '&':
			prev := ""
			if len(cur) > 0 {
				last := []rune(cur[len(cur)-1])
				prev = string(last[len(last)-1:])
			}
			if prev == ">" || prev == "<" || (i+1 < n && rs[i+1] == '>') {
				cur = append(cur, "&")
				i++
				continue
			}
			return nil, false
		case ch == ';' || ch == '\n':
			out = append(out, join())
			cur = nil
			i++
			continue
		}
		cur = append(cur, string(ch))
		i++
	}
	if quote != 0 {
		return nil, false
	}
	out = append(out, join())
	var res []string
	for _, s := range out {
		if t := pyStrip(s); t != "" {
			res = append(res, t)
		}
	}
	return res, true
}

func ptLastIsSpace(piece string) bool {
	rs := []rune(piece)
	return len(rs) > 0 && isPySpace(rs[len(rs)-1])
}

var (
	ptEchoOnce sync.Once
	ptEchoRe   *regexp2.Regexp
)

func ptEchoBoundary(stmts []string) (string, bool) {
	ptEchoOnce.Do(func() { ptEchoRe, _ = pyCompile(`echo\s+[A-Za-z0-9_][A-Za-z0-9_.-]*`, 0) })
	if ptEchoRe == nil {
		return "", false
	}
	var echoes []string
	for _, s := range stmts {
		if pyUnicodeRisky(s) {
			return "", false
		}
		if pyFullmatch(ptEchoRe, s) != nil {
			echoes = append(echoes, s)
		}
	}
	if len(echoes) != 1 {
		return "", true
	}
	return strings.FieldsFunc(echoes[0], isPySpace)[1], true
}

// ptIsHarmless is post_run_classify._is_harmless.
func ptIsHarmless(tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	switch tokens[0] {
	case "cd":
		return len(tokens) <= 2 && (len(tokens) == 1 || tokens[1] != "-")
	case "export":
		if len(tokens) < 2 {
			return false
		}
		for _, t := range tokens[1:] {
			if !ptIsAssign(t) {
				return false
			}
		}
		return true
	case "set":
		rest := tokens[1:]
		if len(rest) == 0 {
			return false
		}
		ok := true
		for j, t := range rest {
			if ptSetFlag(t) {
				continue
			}
			if ptIn(t, "pipefail", "errexit", "nounset", "xtrace") && j > 0 && strings.HasSuffix(rest[j-1], "o") {
				continue
			}
			ok = false
		}
		return ok
	}
	for _, t := range tokens {
		if !ptIsAssign(t) {
			return false
		}
	}
	return true
}

// ptSetFlag is ^[-+][euxo]+$ (re.match with $: a trailing "\n" allowed).
func ptSetFlag(t string) bool {
	t = strings.TrimSuffix(t, "\n")
	if len(t) < 2 || (t[0] != '-' && t[0] != '+') {
		return false
	}
	return strings.Trim(t[1:], "euxo") == ""
}

// ptUnsafeCompoundOutput is post_run_classify.unsafe_compound_output.
func ptUnsafeCompoundOutput(command string) (bool, bool) {
	stmts, ok := ptSplitStatements(command)
	if !ok {
		return true, true
	}
	var producers []string
	for _, s := range stmts {
		toks, err := ptShlexSplit(s)
		if err != nil {
			return true, true
		}
		if !ptIsHarmless(toks) {
			producers = append(producers, s)
		}
	}
	if len(producers) < 2 {
		return false, true
	}
	if len(producers) == 2 {
		b, ok := ptEchoBoundary(producers)
		if !ok {
			return false, false
		}
		if b != "" {
			return false, true
		}
	}
	for _, s := range producers {
		p, ok := ptDetectPattern(s)
		if !ok {
			return false, false
		}
		if p != "" || ptBuildClassify(s) {
			return true, true
		}
		e, ok := ptShapeEligible(s)
		if !ok {
			return false, false
		}
		if e {
			return true, true
		}
	}
	return false, true
}
