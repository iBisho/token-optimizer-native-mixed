package main

// pt_readonly.go: bash_compress slice 3, the "not read-only" decision:
// pipeline_analyzer.is_read_only_pipeline, post_run_classify.classify /
// eligible_effective, pipe_file_compress.classify_safe_pipeline,
// build_output_compress.classify_by_shape and coverage_funnel.reject_category.

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

var ptReadOnlySingle = map[string]bool{}
var ptReadOnlyCompound = map[[2]string]bool{}

func init() {
	for _, c := range strings.Fields("git pytest py.test jest vitest rspec ls find eslint flake8 pylint shellcheck rubocop mypy " +
		"tail journalctl tree tsc webpack esbuild mocha karma tox nox ava gradle gradlew mvn deno bun sqlite3 wc du df " +
		"jq yq csvtool mlr csvcut grep rg ag ack head sort uniq cut tr column nl fmt fold paste join comm sed " +
		"cat echo printf printenv which type file stat dirname basename realpath readlink date id whoami hostname " +
		"pwd ps uptime uname true false test [ gzip gunzip bzip2 bunzip2 xz unxz zcat bzcat xzcat ping traceroute nslookup dig host") {
		ptReadOnlySingle[c] = true
	}
	pairs := "git status,git log,git diff,git show,git branch,git blame,git grep,git ls-files,git ls-tree,git rev-parse," +
		"git rev-list,git describe,git shortlog,git stash,git remote,npx jest,npx vitest,npm test,cargo test,go test," +
		"ruff check,biome lint,golangci-lint run,pip list,pip3 list,npm ls,pnpm list,docker ps,brew list,vite build," +
		"next build,go build,cypress run,playwright test,npx cypress,npx playwright,npx mocha,npx karma,npx ava," +
		"gradle test,gradlew test,mvn test,deno test,bun test,docker logs,docker inspect,docker images,docker info," +
		"docker version,docker compose,kubectl get,kubectl describe,kubectl logs,kubectl top,kubectl events," +
		"kubectl explain,kubectl api-resources,kubectl api-versions,helm list,helm status,helm history,helm get," +
		"terraform plan,terraform show,terraform output,tofu plan,tofu show,tofu output,gh run,gh pr,gh issue," +
		"gh workflow,gh release,yarn test,make -n,cargo check"
	for _, p := range strings.Split(pairs, ",") {
		a, b, _ := strings.Cut(p, " ")
		ptReadOnlyCompound[[2]string{a, b}] = true
	}
}

var ptNeverReadOnly = map[string]bool{"bash": true, "sh": true, "zsh": true, "dash": true, "fish": true, "ksh": true,
	"sudo": true, "su": true, "doas": true, "pkexec": true, "python": true, "python3": true, "python2": true,
	"node": true, "ruby": true, "perl": true, "php": true, "lua": true, "eval": true, "exec": true, "source": true,
	"env": true, "command": true, "xargs": true}

var ptGitReadOnlySubs = map[string]bool{"status": true, "log": true, "diff": true, "show": true, "branch": true,
	"blame": true, "grep": true, "ls-files": true, "ls-tree": true, "rev-parse": true, "rev-list": true,
	"describe": true, "shortlog": true, "stash": true, "remote": true}

func ptStartsDigit(t string) bool { return t != "" && t[0] >= '0' && t[0] <= '9' }

// ptIsRedirectToken is pipeline_analyzer._is_redirect_token.
func ptIsRedirectToken(tok string) bool {
	switch tok {
	case ">", ">>", "<", "<<", "<>", ">&", "&>":
		return true
	}
	if ptStartsDigit(tok) && strings.ContainsAny(tok, "<>") {
		rest := ptLeadDigits(tok)
		if rest != "" && strings.ContainsRune("><&", rune(rest[0])) {
			return true
		}
	}
	return false
}

func ptRedirectHasFileTarget(tok string) bool {
	switch tok {
	case ">", ">>", "<", "<<", "<>":
		return true
	}
	if ptStartsDigit(tok) {
		rest := ptLeadDigits(tok)
		if strings.HasPrefix(rest, ">&") {
			return false
		}
		if strings.HasPrefix(rest, ">") || strings.HasPrefix(rest, "<") {
			return true
		}
	}
	return tok == "&>" || tok == "&>>"
}

// ptStripRedirections is _strip_redirections.
func ptStripRedirections(tokens []string) ([]string, bool) {
	var clean []string
	fileRedirect := false
	for i := 0; i < len(tokens); {
		tok := tokens[i]
		if ptIsRedirectToken(tok) {
			i++
			if ptRedirectHasFileTarget(tok) {
				if i < len(tokens) && !ptIsRedirectToken(tokens[i]) {
					if !ptSafeRedirectTargets[tokens[i]] && tokens[i] != "" {
						fileRedirect = true
					}
					i++
				} else {
					fileRedirect = true
				}
			}
			continue
		}
		clean = append(clean, tok)
		i++
	}
	return clean, fileRedirect
}

// ptGluedOperator is _token_has_glued_operator.
func ptGluedOperator(tok string) bool {
	if ptIn(tok, "|", "|&", "&&", "||", ";") {
		return false
	}
	for _, ch := range []string{"|", ";"} { // frozenset iteration order does not matter: any hit returns True
		if !strings.Contains(tok, ch) {
			continue
		}
		if ch == "|" {
			open, close := -1, -1
			if strings.Contains(tok, "[") && strings.Contains(tok, "]") {
				open, close = strings.Index(tok, "["), strings.LastIndex(tok, "]")
			} else if strings.Contains(tok, "(") && strings.Contains(tok, ")") {
				open, close = strings.Index(tok, "("), strings.LastIndex(tok, ")")
			}
			if open >= 0 {
				p := strings.Index(tok, "|")
				if open < p && p < close {
					continue
				}
			}
		}
		return true
	}
	return false
}

// ptIsStageReadOnly is pipeline_analyzer._is_stage_read_only.
func ptIsStageReadOnly(tokens []string) (bool, string) {
	if len(tokens) == 0 {
		return false, "empty-stage"
	}
	start := 0
	for start < len(tokens) && strings.Contains(tokens[start], "=") && !strings.HasPrefix(tokens[start], "-") {
		start++
	}
	if start >= len(tokens) {
		return false, "env-only-stage"
	}
	cmd := tokens[start]
	sub := ""
	if start+1 < len(tokens) {
		sub = tokens[start+1]
	}
	var remaining []string
	if start+2 < len(tokens) {
		remaining = tokens[start+2:]
	}
	if ptNeverReadOnly[cmd] {
		switch cmd {
		case "python", "python3", "python2":
			if sub == "-m" && start+2 < len(tokens) && ptIn(tokens[start+2], "pytest", "unittest", "json.tool") {
				return true, "python-m-whitelisted-module"
			}
			return false, "python-not-whitelisted"
		case "node":
			if sub == "-e" {
				return false, "node-e-arbitrary-code"
			}
			if ptAnyContains(tokens[start+1:], ".json") {
				return true, "node-json-inspection"
			}
			return false, "node-not-whitelisted"
		}
		return false, "never-read-only:" + cmd
	}
	switch cmd {
	case "git":
		if sub == "" {
			return false, "git-no-subcmd"
		}
		if !ptGitReadOnlySubs[sub] {
			return false, "git-forbidden-subcmd:" + sub
		}
		if sub == "branch" {
			for _, t := range remaining {
				if ptIn(t, "-d", "-D", "--delete", "-m", "-M", "--move", "-c", "-C", "--copy") {
					return false, "git-branch-destructive-flag:" + t
				}
				if len(t) > 2 && strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "--") && strings.ContainsAny(t[1:], "dDmMcC") {
					return false, "git-branch-destructive-flag:" + t
				}
			}
		}
		return true, "git-read-only"
	case "find":
		for _, t := range tokens[start:] {
			if ptIn(t, "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprint0", "-fls") {
				return false, "find-destructive-flag:" + t
			}
		}
		return true, "find-read-only"
	case "sqlite3":
		for _, t := range tokens[start:] {
			lt := strings.ToLower(t) // the keywords are ASCII; non-ASCII tokens are refused by the caller
			for _, kw := range []string{"insert", "update", "delete", "drop", "alter", "create", "replace", "vacuum", "pragma"} {
				if strings.Contains(lt, kw) {
					return false, "sqlite3-mutation:" + kw
				}
			}
			if lt == ".import" || lt == ".restore" {
				return false, "sqlite3-dotcmd-write:" + lt
			}
		}
		return true, "sqlite3-read-only"
	case "sed":
		for _, a := range tokens[start+1:] {
			if a == "-i" || (strings.HasPrefix(a, "-") && strings.Contains(strings.ReplaceAll(a, "-", ""), "i")) {
				return false, "sed-in-place"
			}
		}
		return true, "sed-read-only"
	case "deno", "bun":
		if sub != "test" {
			return false, cmd + "-forbidden-subcmd:" + sub
		}
		return true, cmd + "-test-only"
	case "mvn":
		if sub != "test" {
			return false, "mvn-forbidden-subcmd:" + sub
		}
		return true, "mvn-test-only"
	}
	if ptReadOnlyCompound[[2]string{cmd, sub}] {
		if cmd == "kubectl" {
			for _, a := range remaining {
				if a == "secret" || a == "secrets" || strings.HasPrefix(a, "secret/") || strings.HasPrefix(a, "secrets/") {
					return false, "kubectl-secrets"
				}
			}
		}
		third := ""
		if start+2 < len(tokens) {
			third = tokens[start+2]
		}
		if cmd == "docker" && sub == "compose" {
			if ptIn(third, "ps", "logs", "config", "images", "version", "top", "events") {
				return true, "docker-compose-read-only"
			}
			if ptIn(third, "up", "down", "build", "run", "exec", "pull", "push", "restart", "start", "stop", "rm") {
				return false, "docker-compose-side-effect"
			}
			return false, "docker-compose-unknown"
		}
		if cmd == "gh" {
			if ptIn(third, "view", "list", "checks", "diff", "status") {
				return true, "gh-read-only"
			}
			return false, "gh-forbidden-action:" + third
		}
		return true, "compound-whitelist"
	}
	if ptReadOnlySingle[cmd] {
		return true, "single-whitelist"
	}
	return false, "not-whitelisted:" + cmd
}

// ptIsReadOnlyPipeline is pipeline_analyzer.is_read_only_pipeline.
func ptIsReadOnlyPipeline(command string) (bool, string) {
	if command == "" {
		return false, "empty-or-non-string"
	}
	if pyStrip(command) == "" {
		return false, "whitespace-only"
	}
	switch {
	case strings.ContainsAny(command, "\n\r"):
		return false, "contains-newline-injection"
	case strings.Contains(command, "$(") || strings.Contains(command, "`"):
		return false, "contains-command-substitution"
	case strings.Contains(command, "<(") || strings.Contains(command, ">("):
		return false, "contains-process-substitution"
	}
	tokens, err := ptShlexOpts(command, true, "")
	if err != nil {
		return false, "unparseable-quoting"
	}
	if len(tokens) == 0 {
		return false, "empty-after-split"
	}
	for _, t := range tokens {
		if ptGluedOperator(t) {
			return false, "glued-operator-in-token:" + t
		}
		if t == "&" {
			return false, "bare-ampersand-async"
		}
	}
	var stages [][]string
	var cur []string
	for _, t := range tokens {
		if ptIn(t, "|", "|&", "&&", "||", ";") {
			if len(cur) > 0 {
				stages = append(stages, cur)
				cur = nil
			}
		} else {
			cur = append(cur, t)
		}
	}
	if len(cur) > 0 {
		stages = append(stages, cur)
	}
	if len(stages) == 0 {
		return false, "no-stages"
	}
	for i, st := range stages {
		clean, fileRedirect := ptStripRedirections(st)
		if fileRedirect {
			return false, fmt.Sprintf("stage-%d:file-redirect-write", i+1)
		}
		if len(clean) == 0 {
			continue
		}
		if ok, reason := ptIsStageReadOnly(clean); !ok {
			return false, fmt.Sprintf("stage-%d:%s", i+1, reason)
		}
	}
	return true, "all-stages-read-only"
}

// ptRejectCategory is coverage_funnel.reject_category; ok=false when
// str.lower() might differ (non-ASCII text).
func ptRejectCategory(reason string) (string, bool) {
	text := pyStrip(reason)
	if strings.HasPrefix(text, "stage-") {
		i := len("stage-")
		j := i
		for j < len(text) && text[j] >= '0' && text[j] <= '9' {
			j++
		}
		if j > i && j < len(text) && text[j] == ':' {
			text = text[j+1:]
		}
	}
	text, _, _ = strings.Cut(text, ":")
	text = pyStrip(text)
	if !ptASCII(text) {
		return "", false
	}
	text = strings.ToLower(text)
	var b strings.Builder
	inBad := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			b.WriteByte(c)
			inBad = false
		} else if !inBad {
			b.WriteByte('-')
			inBad = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 48 {
		out = out[:48]
	}
	if out == "" {
		out = "unknown"
	}
	return out, true
}

// ptPostRunMode is post_run_classify.mode().
func ptPostRunMode() string {
	switch strings.ToLower(pyStrip(os.Getenv("TOKEN_OPTIMIZER_POST_RUN_CLASSIFY"))) {
	case "0", "off", "false", "no":
		return "off"
	case "1", "on", "true", "yes":
		return "on"
	case "shadow":
		return "shadow"
	}
	return "on"
}

var ptCompoundWords = map[string]bool{"for": true, "while": true, "until": true, "if": true, "then": true, "else": true,
	"elif": true, "fi": true, "do": true, "done": true, "case": true, "esac": true, "function": true, "select": true,
	"{": true, "}": true, "[[": true, "]]": true}

var (
	ptRewriteOnce                sync.Once
	ptLeadAssignRe, ptGitCRe     *regexp2.Regexp
	ptGitCStartRe, ptPipeSplitRe *regexp2.Regexp
	ptRewriteErr                 error
)

func ptRewriteRegex() bool {
	ptRewriteOnce.Do(func() {
		word := `(?:'[^']*'|"(?:[^"\\]|\\.)*"|[^\s'";&|<>])+`
		var errs [4]error
		ptLeadAssignRe, errs[0] = pyCompile(`^(?:[A-Za-z_][A-Za-z0-9_]*=(?:`+word+`)?\s+)+`, 0)
		ptGitCRe, errs[1] = pyCompile(`^git((?:\s+-C\s+`+word+`)+)(?=\s)`, 0)
		ptGitCStartRe, errs[2] = pyCompile(`^git\s+-C\b`, 0)
		ptPipeSplitRe, errs[3] = pyCompile(`\|&?`, 0)
		for _, e := range errs {
			if e != nil && ptRewriteErr == nil {
				ptRewriteErr = e
			}
		}
	})
	return ptRewriteErr == nil
}

// ptRewriteEffective is _rewrite_effective ("" = None).
func ptRewriteEffective(stmt string) string {
	text := pyStrip(stmt)
	if m := pyMatch(ptLeadAssignRe, text); m != nil {
		text = pySliceFrom(text, m.Index+m.Length)
	}
	if strings.HasPrefix(text, "git") && pyMatch(ptGitCStartRe, text) != nil {
		m := pyMatch(ptGitCRe, text)
		if m == nil {
			return ""
		}
		text = "git" + pySliceFrom(text, m.Index+m.Length)
	}
	return pyStrip(text)
}

// ptPRClassify is post_run_classify.classify ("" = None).
func ptPRClassify(command string) string {
	stmts, ok := ptSplitStatements(command)
	if !ok || len(stmts) == 0 {
		return ""
	}
	var remaining []string
	for _, s := range stmts {
		toks, err := ptShlexOpts(s, true, "|")
		if err != nil {
			return ""
		}
		for _, t := range toks {
			if ptCompoundWords[t] {
				return ""
			}
		}
		if ptIsHarmless(toks) {
			continue
		}
		remaining = append(remaining, s)
	}
	if len(remaining) != 1 {
		return ""
	}
	return ptRewriteEffective(remaining[0])
}

var ptCandidateHeads = map[string]bool{}

func init() {
	for _, h := range strings.Fields("git grep rg ag ack wc du df ls sqlite3 pytest py.test python python3 rspec mocha karma " +
		"cypress playwright npx go cargo tox nox nox-sessions gradle gradlew ./gradlew mvn deno bun ava npm jest vitest " +
		"gh terraform tofu mypy") {
		ptCandidateHeads[h] = true
	}
}

// ptEligibleEffective is post_run_classify.eligible_effective ("" = None).
func ptEligibleEffective(command string) (string, bool) {
	if !ptRewriteRegex() {
		return "", false
	}
	eff := ptPRClassify(command)
	if eff == "" || eff == pyStrip(command) {
		return "", true
	}
	if toks, err := ptShlexSplit(eff); err != nil {
		return "", true // _is_file_content_print: True
	} else if len(toks) >= 2 && toks[0] == "git" && toks[1] == "show" {
		for _, t := range toks[2:] {
			if strings.Contains(t, ":") && !strings.HasPrefix(t, "-") {
				return "", true
			}
		}
	}
	candidate := false
	for _, stage := range pySplit(ptPipeSplitRe, eff) {
		var words []string
		for _, w := range strings.FieldsFunc(stage, isPySpace) {
			if !ptIsAssign(w) {
				words = append(words, w)
			}
		}
		if len(words) > 0 && ptCandidateHeads[strings.Trim(words[0], `'"`)] {
			candidate = true
			break
		}
	}
	if !candidate {
		return "", true
	}
	if ok, _ := ptIsReadOnlyPipeline(eff); !ok {
		return "", true
	}
	p, ok := ptDetectPattern(eff)
	if !ok {
		return "", false
	}
	switch p {
	case "git_diff", "search_results", "disk_stats", "pytest", "sqlite3", "ls", "git_status", "git_ls",
		"gh_run_log", "gh_list", "terraform_plan", "mypy":
		return eff, true
	}
	return "", true
}

var ptLineOriented = map[string]bool{"search_results": true, "find": true, "ls": true, "list": true, "disk_stats": true,
	"lint": true, "logs": true}

func ptAllKnownPipe(p string) bool {
	return ptLineOriented[p] || ptIn(p, "git_diff", "git_log", "git_status", "tree", "k8s", "pytest", "jest", "build", "sqlite3", "csv")
}

// ptStageHasLegacyLimit is _stage_has_explicit_limit(strict_legacy_num=True).
func ptStageHasLegacyLimit(re *ptGateRegexps, tokens []string) bool {
	if ptStageHasExplicitLimit(re, tokens) {
		return true
	}
	clean := ptStripEnvAndGitC(tokens)
	if len(clean) == 0 || (clean[0] != "head" && clean[0] != "tail") {
		return false
	}
	for _, a := range clean[1:] {
		if len(a) >= 2 && a[0] == '-' && strings.Trim(a[1:], "0123456789") == "" {
			return true
		}
	}
	return false
}

// ptClassifySafePipeline reports whether classify_safe_pipeline(command)
// returns a value (ok=false: not sure).
func ptClassifySafePipeline(re *ptGateRegexps, command string) (bool, bool) {
	p, ok := ptClassifySafePipelinePattern(re, command)
	return p != "", ok
}

// ptClassifySafePipelinePattern is classify_safe_pipeline(command)[1] ("" =
// None; ok=false: not sure).
func ptClassifySafePipelinePattern(re *ptGateRegexps, command string) (string, bool) {
	var cls ptPipeClass
	found, ok := ptClassifySafePipelineInner(re, command, &cls)
	if !ok || !found {
		return "", ok
	}
	return cls.pattern, true
}

// ptPipeClass is classify_safe_pipeline's (producer tokens, pattern).
type ptPipeClass struct {
	producer []string
	pattern  string
}

func ptClassifySafePipelineInner(re *ptGateRegexps, command string, out *ptPipeClass) (bool, bool) {
	toks := ptTokenizeShell(command)
	if len(toks) == 0 {
		return false, true
	}
	for _, t := range toks {
		if !t.quoted && ptCompoundWords[t.s] {
			return false, true
		}
	}
	var stmts [][]ptShTok
	var cur []ptShTok
	for _, t := range toks {
		if !t.quoted && (t.s == "&&" || t.s == ";") {
			if len(cur) > 0 {
				stmts = append(stmts, cur)
				cur = nil
			}
		} else {
			cur = append(cur, t)
		}
	}
	if len(cur) > 0 {
		stmts = append(stmts, cur)
	}
	if len(stmts) == 0 {
		return false, true
	}
	var remaining [][]ptShTok
	for _, st := range stmts {
		hasPipe := false
		for _, t := range st {
			if !t.quoted && (t.s == "|" || t.s == "|&") {
				hasPipe = true
			}
		}
		if !hasPipe && len(remaining) == 0 {
			clean, ok := ptStripSafeRedirects(st)
			if !ok {
				return false, true
			}
			if ptIsHarmlessPrefix(clean) {
				continue
			}
		}
		remaining = append(remaining, st)
	}
	if len(remaining) != 1 {
		return false, true
	}
	var stages [][]ptShTok
	cur = nil
	for _, t := range remaining[0] {
		if !t.quoted && (t.s == "|" || t.s == "|&") {
			if len(cur) == 0 {
				return false, true
			}
			stages = append(stages, cur)
			cur = nil
		} else {
			cur = append(cur, t)
		}
	}
	if len(cur) == 0 {
		return false, true
	}
	stages = append(stages, cur)
	var clean [][]string
	for _, st := range stages {
		c, ok := ptStripSafeRedirects(st)
		if !ok || len(c) == 0 {
			return false, true
		}
		if ptStageHasLegacyLimit(re, c) {
			return false, true
		}
		norm := ptStripEnvAndGitC(c)
		if len(norm) == 0 {
			return false, true
		}
		if ok, _ := ptIsStageReadOnly(norm); !ok {
			return false, true
		}
		clean = append(clean, norm)
	}
	var trailing []string
	idx := len(clean) - 1
	for idx > 0 && ptIn(clean[idx][0], "sort", "uniq", "head", "tail") {
		trailing = append(trailing, clean[idx][0])
		idx--
	}
	producer := clean[idx]
	var pattern string
	switch {
	case len(producer) >= 2 && producer[0] == "git" && producer[1] == "show" && ptGitShowFileContent(producer):
		pattern = ""
	case len(producer) >= 2 && producer[0] == "git" && producer[1] == "grep":
		pattern = "search_results"
	default:
		p, ok := ptDetectTokens(producer)
		if !ok {
			return false, false
		}
		pattern = p
	}
	if pattern == "" || !ptAllKnownPipe(pattern) {
		return false, true
	}
	for _, f := range trailing {
		if (f == "sort" || f == "uniq") && !ptLineOriented[pattern] {
			return false, true
		}
	}
	*out = ptPipeClass{producer: producer, pattern: pattern}
	return true, true
}

func ptGitShowFileContent(tokens []string) bool {
	for _, t := range tokens[2:] {
		if strings.Contains(t, ":") && !strings.HasPrefix(t, "-") {
			return true
		}
	}
	return false
}

// ptIsHarmlessPrefix is pipe_file_compress._is_harmless_prefix (same rules
// as post_run_classify._is_harmless except `set`, which stops at the first
// non-flag word).
func ptIsHarmlessPrefix(tokens []string) bool {
	if len(tokens) > 0 && tokens[0] == "set" {
		rest := tokens[1:]
		if len(rest) == 0 {
			return false
		}
		for j, t := range rest {
			if ptSetFlag(t) {
				continue
			}
			if ptIn(t, "pipefail", "errexit", "nounset", "xtrace") && j > 0 && strings.HasSuffix(rest[j-1], "o") {
				continue
			}
			return false
		}
		return true
	}
	return ptIsHarmless(tokens)
}

var (
	ptShapeOnce sync.Once
	ptShapeRe   *regexp2.Regexp
)

// ptClassifyByShape is build_output_compress.classify_by_shape(output,
// command); ok=false: not sure.
func ptClassifyByShape(output, command string) (bool, bool) {
	ptShapeOnce.Do(func() {
		pats := []string{`(?:error\[E\d{4}\])`, `(?:^error:)`, `(?:^warning:)`, `(?:\bFAILED\b)`, `(?:\bTraceback\b)`,
			`(?:Compiling\s)`, `(?:Building\s)`, `(?:Finished\s)`, `(?:--> .*:\d+:\d+)`, `(?:\w+:\d+:\d+:\s*(error|warning))`,
			`(?:\w+:\d+:\s*(error|warning))`, `(?:make:\s*\*\*\*)`, `(?:npm\s+ERR!)`, `(?:npm\s+WARN)`, `(?:\d+\s+passed)`,
			`(?:\d+\s+failed)`, `(?:::\s*\w+\s+PASSED)`, `(?:::\s*\w+\s+FAILED)`, `(?:::\s*\w+\s+SKIPPED)`,
			`(?i:BUILD\s+(SUCCESSFUL|FAILED|SUCCESS|FAILURE))`, `(?:Tests:\s)`, `(?:Test Suites:\s)`,
			`(?:undefined reference to)`, `(?:cannot find -l)`, `(?:ld:\s*(error|warning))`, `(?:note:)`,
			`(?:error: could not compile)`, `(?:Collecting\s)`, `(?:Downloading\s)`, `(?:Using cached\s)`,
			`(?:Successfully installed)`, `(?:added \d+ package)`, `(?:removed \d+ package)`, `(?:^=== RUN\s+)`,
			`(?:^--- (?:PASS|FAIL|SKIP):\s+)`, `(?:^test result:\s+)`}
		ptShapeRe, _ = pyCompile(strings.Join(pats, "|"), 0)
	})
	if ptShapeRe == nil {
		return false, false
	}
	if output == "" {
		return false, true
	}
	if command != "" {
		e, ok := ptShapeEligible(command)
		if !ok {
			return false, false
		}
		if !e {
			return false, true
		}
	}
	lines := pySplitlines(output)
	if len(lines) < 25 {
		return false, true
	}
	if pyUnicodeRisky(output) {
		return false, false
	}
	n := 0
	for _, l := range lines {
		if pySearch(ptShapeRe, l) != nil {
			n++
			if n >= 3 {
				return true, true
			}
		}
	}
	return false, true
}

// ptNotReadOnlyGate is the not-read-only branch of bash_compress_hook._run
// up to its coverage row. reason is the not_read_only row the hook writes
// when nothing compresses; pipe: hook_try_pipe_compress runs first (a safe
// pipeline without error patterns); build: _try_build_output_compress runs
// next. ok=false when it compresses another way (or this port is not sure).
func ptNotReadOnlyGate(re *ptGateRegexps, command, stdout string) (reason string, build, pipe, ok bool) {
	isRO, reason := ptIsReadOnlyPipeline(command)
	if isRO {
		return "", false, false, false // the read-only compression pipeline
	}
	if ptPostRunMode() != "off" {
		eff, ok := ptEligibleEffective(command)
		if !ok || eff != "" {
			return "", false, false, false // compressed as the effective command (or a shadow row)
		}
	}
	switch strings.ToLower(pyStrip(os.Getenv("TOKEN_OPTIMIZER_POST_RUN_CLASSIFY"))) {
	case "0", "off", "false", "no", "shadow":
	default:
		pattern, ok := ptClassifySafePipelinePattern(re, command)
		if !ok || !ptErrGateRegex() {
			return "", false, false, false
		}
		pipe = pattern != "" && !ptStdoutHasErrorPatterns(stdout, pattern == "search_results")
	}
	if stdout != "" && len(pySplitlines(stdout)) >= 25 {
		if ptBuildClassify(command) {
			return reason, true, pipe, true // build output compression
		}
		shape, ok := ptClassifyByShape(stdout, command)
		if !ok {
			return "", false, false, false
		}
		if shape {
			return reason, true, pipe, true
		}
	}
	return reason, false, pipe, true
}
