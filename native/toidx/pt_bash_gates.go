package main

// pt_bash_gates.go: the bash_compress_hook gates for 100+ character stdout
// that end without compression (slice 1 of the bash_compress port):
//
//   - the already-compressed marker ("[Full result archived", "[bash_compress]")
//   - pipe_file_compress.has_explicit_output_limit (head -n, tail -n, sed -n)
//   - large_output_policy.is_deliberate_content_read (bare cat chains, jq,
//     inline scripts), reached only when "cat" is not in the command (a
//     command with "cat" goes through hook_try_cat_reread: Python)
//
// Each ends in one coverage row and, with a thrash nudge, the raw envelope.

import (
	"strings"
	"sync"
	"unicode"

	"github.com/dlclark/regexp2"
)

type ptGateRegexps struct {
	sedFallback, headTailFallback, sedRange *regexp2.Regexp
	jq, inlineScript, catSeg, chainSplit    *regexp2.Regexp
	catMatch                                *regexp2.Regexp
}

var (
	ptGateOnce sync.Once
	ptGateRe   *ptGateRegexps
)

const ptCmdPrefix = `(?:^|[;&|\n]|\|\||&&)\s*(?:[A-Za-z_][A-Za-z0-9_]*=\S*\s+)*`

func ptGateRegex() *ptGateRegexps {
	ptGateOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptGateRegexps{
			sedFallback:      c(`\bsed\b[^\n|;&]*\s-[a-zA-Z]*n\b`, 0),
			headTailFallback: c(`\b(?:head|tail)\b[^\n|;&]*\s(?:-[nc]\s*\d|--lines|--bytes)`, 0),
			sedRange:         c(`(?:^|;)\s*\d+\s*(?:,\s*(?:\d+|\$))?\s*[pq]\b`, 0),
			jq:               c(ptCmdPrefix+`(?:jq|yq)\b`, 0),
			inlineScript:     c(ptCmdPrefix+`(?:python3?(?:\.\d+)?\s+(?:[^;&|\n]*?-c\b|-\s*<<)|(?:node|ruby|perl)\s+[^;&|\n]*?-e\b)`, 0),
			catSeg:           c(`^\s*(?:[A-Za-z_][A-Za-z0-9_]*=\S*\s+)*(?:cd|cat|nl|bat)\b`, 0),
			chainSplit:       c(`\s*(?:&&|\|\||;|\n)\s*`, 0),
			catMatch:         c(`^\s*(?:[A-Za-z_][A-Za-z0-9_]*=\S*\s+)*(?:cat|nl|bat)\b`, 0),
		}
		if firstErr == nil {
			ptGateRe = r
		}
	})
	return ptGateRe
}

type ptShTok struct {
	s      string
	quoted bool
}

func ptIsASCIIDigit(r rune) bool { return r >= '0' && r <= '9' }

// ptTokenizeShell is pipe_file_compress._tokenize_shell; nil = None. The
// caller hands off commands holding non-ASCII digits (str.isdigit()).
func ptTokenizeShell(cmd string) []ptShTok {
	if cmd == "" || strings.ContainsAny(cmd, "\n\r") {
		return nil
	}
	rs := []rune(cmd)
	n := len(rs)
	has := func(i int, s string) bool {
		rr := []rune(s)
		if i+len(rr) > n {
			return false
		}
		for k, r := range rr {
			if rs[i+k] != r {
				return false
			}
		}
		return true
	}
	var toks []ptShTok
	var cur []rune
	curQuoted := false
	flush := func() {
		if len(cur) > 0 || curQuoted {
			toks = append(toks, ptShTok{string(cur), curQuoted})
			cur, curQuoted = nil, false
		}
	}
	quote := rune(0)
	for i := 0; i < n; {
		ch := rs[i]
		if quote != 0 {
			if quote == '"' {
				if ch == '\\' && i+1 < n {
					nxt := rs[i+1]
					if nxt == '"' || nxt == '\\' || nxt == '$' || nxt == '`' {
						cur = append(cur, nxt)
					} else {
						cur = append(cur, '\\', nxt)
					}
					i += 2
					continue
				}
				if ch == '`' || has(i, "$(") {
					return nil
				}
				if ch == '"' {
					quote = 0
					i++
					continue
				}
				cur = append(cur, ch)
				i++
				continue
			}
			if ch == '\'' {
				quote = 0
				i++
				continue
			}
			cur = append(cur, ch)
			i++
			continue
		}
		switch {
		case ch == ' ' || ch == '\t':
			flush()
			i++
			continue
		case ch == '#' && len(cur) == 0 && !curQuoted:
			i = n
			continue
		case ch == '\\':
			if i+1 >= n {
				return nil
			}
			cur = append(cur, rs[i+1])
			curQuoted = true
			i += 2
			continue
		case ch == '\'' || ch == '"':
			quote = ch
			curQuoted = true
			i++
			continue
		case ch == '`' || has(i, "$(") || has(i, "<(") || has(i, ">(") || has(i, "<<"):
			return nil
		case strings.ContainsRune("(){}", ch):
			return nil
		case has(i, "||"):
			return nil
		case has(i, "&&"):
			flush()
			toks = append(toks, ptShTok{"&&", false})
			i += 2
			continue
		case has(i, "|&"):
			flush()
			toks = append(toks, ptShTok{"|&", false})
			i += 2
			continue
		case ch == '|' || ch == ';':
			flush()
			toks = append(toks, ptShTok{string(ch), false})
			i++
			continue
		}
		if ptIsASCIIDigit(ch) && len(cur) == 0 && !curQuoted {
			j := i
			for j < n && ptIsASCIIDigit(rs[j]) {
				j++
			}
			if j < n && (rs[j] == '>' || rs[j] == '<') {
				opEnd := j + 1
				if opEnd < n && (rs[opEnd] == '>' || rs[opEnd] == '&') {
					opEnd++
					if rs[opEnd-1] == '&' {
						for opEnd < n && ptIsASCIIDigit(rs[opEnd]) {
							opEnd++
						}
					}
				}
				toks = append(toks, ptShTok{string(rs[i:opEnd]), false})
				i = opEnd
				continue
			}
		}
		switch {
		case has(i, "&>>"):
			flush()
			toks = append(toks, ptShTok{"&>>", false})
			i += 3
			continue
		case has(i, "&>") || has(i, ">&"):
			flush()
			opEnd := i + 2
			for opEnd < n && ptIsASCIIDigit(rs[opEnd]) {
				opEnd++
			}
			toks = append(toks, ptShTok{string(rs[i:opEnd]), false})
			i = opEnd
			continue
		case has(i, ">>") || has(i, "<>"):
			flush()
			toks = append(toks, ptShTok{string(rs[i : i+2]), false})
			i += 2
			continue
		case ch == '>' || ch == '<':
			flush()
			toks = append(toks, ptShTok{string(ch), false})
			i++
			continue
		case ch == '&':
			return nil
		}
		cur = append(cur, ch)
		i++
	}
	if quote != 0 {
		return nil
	}
	flush()
	return toks
}

func ptLeadDigits(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[i:]
}

func ptIsRedirectOp(t ptShTok) bool {
	if t.quoted || t.s == "" {
		return false
	}
	switch t.s {
	case ">", ">>", "<", "<>", "&>", "&>>", ">&":
		return true
	}
	rest := ptLeadDigits(t.s)
	if rest == "" {
		return false
	}
	return strings.HasPrefix(rest, ">") || strings.HasPrefix(rest, "<") || strings.HasPrefix(rest, "&>")
}

func ptRedirectNeedsTarget(tok string) bool {
	switch tok {
	case ">", ">>", "<", "<>", "&>", "&>>":
		return true
	}
	rest := ptLeadDigits(tok)
	if strings.HasPrefix(rest, ">&") {
		return false
	}
	return strings.HasPrefix(rest, ">") || strings.HasPrefix(rest, "<")
}

var ptSafeRedirectTargets = map[string]bool{"/dev/null": true, "/dev/stderr": true, "/dev/stdout": true, "/dev/fd/1": true, "/dev/fd/2": true}

// ptStripSafeRedirects is _strip_safe_redirects; ok=false = None.
func ptStripSafeRedirects(stage []ptShTok) ([]string, bool) {
	var out []string
	for i := 0; i < len(stage); {
		if ptIsRedirectOp(stage[i]) {
			if ptRedirectNeedsTarget(stage[i].s) {
				if i+1 >= len(stage) || !ptSafeRedirectTargets[stage[i+1].s] {
					return nil, false
				}
				i += 2
				continue
			}
			i++
			continue
		}
		out = append(out, stage[i].s)
		i++
	}
	return out, true
}

// ptIsAssign is _ASSIGN_RE.match: ^[A-Za-z_][A-Za-z0-9_]*=
func ptIsAssign(t string) bool {
	for i := 0; i < len(t); i++ {
		c := t[i]
		switch {
		case c == '=':
			return i > 0
		case c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return false
}

func ptStripEnvAndGitC(tokens []string) []string {
	idx := 0
	for idx < len(tokens) && ptIsAssign(tokens[idx]) {
		idx++
	}
	rest := tokens[idx:]
	if len(rest) >= 4 && rest[0] == "git" && rest[1] == "-C" {
		j := 1
		for j+1 < len(rest) && rest[j] == "-C" {
			j += 2
		}
		rest = append([]string{"git"}, rest[j:]...)
	}
	return rest
}

func ptStageHasExplicitLimit(re *ptGateRegexps, tokens []string) bool {
	clean := ptStripEnvAndGitC(tokens)
	if len(clean) == 0 {
		return false
	}
	cmd, args := clean[0], clean[1:]
	switch cmd {
	case "head", "tail":
		for _, a := range args {
			if a == "-n" || a == "-c" || strings.HasPrefix(a, "-n") || strings.HasPrefix(a, "-c") ||
				strings.HasPrefix(a, "--lines") || strings.HasPrefix(a, "--bytes") {
				return true
			}
		}
	case "sed":
		for _, a := range args {
			if a == "-n" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a[1:], "n")) {
				return true
			}
			if pySearch(re.sedRange, a) != nil {
				return true
			}
		}
	}
	return false
}

// ptHasExplicitOutputLimit is has_explicit_output_limit(command).
func ptHasExplicitOutputLimit(re *ptGateRegexps, command string) bool {
	if command == "" {
		return false
	}
	toks := ptTokenizeShell(command)
	if toks == nil {
		return pySearch(re.sedFallback, command) != nil || pySearch(re.headTailFallback, command) != nil
	}
	var stage []ptShTok
	check := func() bool {
		clean, ok := ptStripSafeRedirects(stage)
		return ok && len(clean) > 0 && ptStageHasExplicitLimit(re, clean)
	}
	for _, t := range toks {
		if !t.quoted && (t.s == "|" || t.s == "|&" || t.s == "&&" || t.s == ";") {
			if check() {
				return true
			}
			stage = nil
		} else {
			stage = append(stage, t)
		}
	}
	return len(stage) > 0 && check()
}

// ptIsDeliberateContentRead is large_output_policy.is_deliberate_content_read.
func ptIsDeliberateContentRead(re *ptGateRegexps, command string) bool {
	if command == "" {
		return false
	}
	if pySearch(re.jq, command) != nil || pySearch(re.inlineScript, command) != nil {
		return true
	}
	var segs []string
	for _, s := range pySplit(re.chainSplit, pyStrip(command)) {
		if t := pyStrip(s); t != "" {
			segs = append(segs, t)
		}
	}
	if len(segs) == 0 {
		return false
	}
	anyCat := false
	for _, s := range segs {
		if pyMatch(re.catMatch, s) != nil {
			anyCat = true
			break
		}
	}
	if !anyCat {
		return false
	}
	for _, s := range segs {
		if pyMatch(re.catSeg, s) == nil || strings.Contains(s, "|") {
			return false
		}
	}
	return true
}

// ptCommandDigitsRisky: a non-ASCII character str.isdigit() may accept.
func ptCommandDigitsRisky(s string) bool {
	for _, r := range s {
		if r >= 0x80 && (unicode.IsDigit(r) || unicode.IsNumber(r)) {
			return true
		}
	}
	return false
}

// ptBashGate decides the gate for stdout of 100+ characters: (gate, reason,
// true) when one of the ported early gates ends the hook, ("", "", false)
// when Python must decide (compression or an unported gate).
func ptBashGate(command, stdout string) (gate, reason string, ok bool) {
	return ptBashGateFull(command, stdout, "", nil, false)
}

// ptBashGateFull is ptBashGate with the stderr and exit status the read-only
// branch's error gates read.
func ptBashGateFull(command, stdout, stderr string, exitCode *int64, exitNonZero bool) (gate, reason string, ok bool) {
	if strings.Contains(stdout, "[Full result archived") || strings.Contains(stdout, "[bash_compress]") {
		return "already_compressed", "marker", true
	}
	re := ptGateRegex()
	if re == nil || pyUnicodeRisky(command) || ptCommandDigitsRisky(command) {
		ptHandOff("bash_unicode")
		return "", "", false
	}
	if ptHasExplicitOutputLimit(re, command) {
		return "not_read_only", "explicit_limit", true
	}
	if strings.Contains(command, "cat") {
		return "cat", "", false // hook_try_cat_reread (pt_cat.go), then ptBashGateRest
	}
	return ptBashGateRest(command, stdout, stderr, exitCode, exitNonZero)
}

// ptBashGateRest is the hook's gates after the cat re-read step.
func ptBashGateRest(command, stdout, stderr string, exitCode *int64, exitNonZero bool) (gate, reason string, ok bool) {
	re := ptGateRegex()
	if re == nil {
		return "", "", false
	}
	if ptIsDeliberateContentRead(re, command) {
		return "not_read_only", "deliberate_read", true
	}
	// post_run_classify.unsafe_compound_output (slice 2)
	if ptCommandFiltersInPlay() {
		ptHandOff("bash_cmd_filters")
		return "", "", false
	}
	unsafe, sure := ptUnsafeCompoundOutput(command)
	if !sure {
		return "", "", false
	}
	if unsafe {
		return "not_read_only", "mixed_output", true
	}
	// Read-only: the error gates before compression (slice 4a).
	if isRO, _ := ptIsReadOnlyPipeline(command); isRO {
		r, ok := ptReadOnlyErrorGate(command, stdout, stderr, exitCode, exitNonZero)
		if !ok {
			if r == "compress" {
				return "compress", "", false // the compression pipeline (pt_bash_compress.go)
			}
			return "", "", false
		}
		return "error_or_short", r, true
	}
	// A harmless-prefix chain whose effective command a pattern compressor
	// takes (post_run_classify.eligible_effective): the read-only path runs
	// on that command. Shadow mode (shadow_measure) is not ported.
	if mode := ptPostRunMode(); mode != "off" {
		eff, ok := ptEligibleEffective(command)
		if !ok {
			return "", "", false
		}
		if eff != "" {
			if mode != "on" {
				ptHandOff("bash_eff_shadow")
				return "", "", false
			}
			r, ok := ptReadOnlyErrorGate(eff, stdout, stderr, exitCode, exitNonZero)
			if !ok {
				if r == "compress" {
					return "compress-eff", "", false
				}
				return "", "", false
			}
			return "error_or_short", r, true
		}
	}
	// Not read-only and no compressor takes it (slice 3).
	why, build, pipe, ok := ptNotReadOnlyGate(re, command, stdout)
	if !ok {
		return "", "", false
	}
	cat, ok := ptRejectCategory(why)
	if !ok {
		return "", "", false
	}
	// The compressors tried in order, else not_read_only/cat (pt_pipe_compress.go,
	// pt_build_compress.go).
	switch {
	case pipe && build:
		return "pipe+build", cat, false
	case pipe:
		return "pipe", cat, false
	case build:
		return "build", cat, false
	}
	return "not_read_only", cat, true
}
