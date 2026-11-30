package main

// pt_build_compress.go: bash_compress slices 5b/5c, the not-read-only build
// output branch of bash_compress_hook._run (_try_build_output_compress) with
// build_output_compress.compress and command_compress_extra's package
// installer compressor, and the read-only "build" pattern (_compress_build).
// Build commands whose structured compressor is not ported (terraform plan,
// gh run view --log, mypy) hand off.

import (
	"fmt"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

type ptBuildRegexps struct {
	errPats, summaryPats, progressPats []*regexp2.Regexp
	normalize, bareNum, hex, tbFile    *regexp2.Regexp
	pkgNoise, pkgSummary               *regexp2.Regexp
}

var (
	ptBuildOnce sync.Once
	ptBuildRe   *ptBuildRegexps
)

func ptBuildRegex() *ptBuildRegexps {
	ptBuildOnce.Do(func() {
		if !ptCoreRegex() {
			return
		}
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptBuildRegexps{}
		// _ERROR_LINE_PATTERNS; searched one line at a time, so the combined
		// regex's MULTILINE and per-pattern (?i:) groups equal these flags.
		for _, p := range []struct {
			s  string
			fl int
		}{
			{`error\[E\d{4}\]`, 0}, {`^error:`, reI}, {`^fatal error:`, reI}, {`\bFAILED\b`, 0}, {`\bTraceback\b`, 0},
			{`AssertionError`, 0}, {`AssertionFailedError`, 0}, {`\w+:\d+:\d+:\s*(error|fatal error)`, reI},
			{`\w+:\d+:\s*(error|fatal error)`, reI}, {`make:\s*\*\*\*.*Error`, reI}, {`npm\s+ERR!`, 0},
			{`undefined reference to`, reI}, {`cannot find -l`, reI}, {`ld:\s*error`, reI}, {`Exception in thread`, reI},
			{`BUILD\s+FAILED`, reI}, {`BUILD\s+FAILURE`, reI}, {`error: could not compile`, reI}, {`error: aborting`, reI},
			{`note: previous declaration`, reI}, {`help: `, reI}, {`panicked at`, reI}, {`thread '.*' panicked`, reI},
			{`^\s*--- FAIL:\s+`, 0}, {`^FAIL\t\S+`, 0}, {`^\s+\S+_test\.go:\d+:`, 0}, {`^test .+? \.\.\. FAILED\s*$`, 0},
			{`^\s*(?:✖|not ok \d+ -)\s+`, 0}, {`^test at \S+:\d+`, 0},
		} {
			r.errPats = append(r.errPats, c(p.s, p.fl))
		}
		r.errPats = append(r.errPats, ptErrorAndForeignPatterns()...)
		// _COMBINED_SUMMARY_RE and _COMBINED_PROGRESS_RE are compiled with
		// re.IGNORECASE as a whole.
		for _, p := range []string{`\d+\s+passed.*`, `\d+\s+failed.*`, `\d+\s+skipped.*`, `\d+\s+errors?.*`, `\d+\s+warnings?.*`,
			`error: could not compile`, `^\s*Finished\s+`, `Build\s+(finished|complete|successful)`, `npm\s+ERR!.*`,
			`Tests:\s+.*`, `Test Suites:\s+.*`, `make:\s*\*\*\*.*`, `BUILD\s+(SUCCESSFUL|FAILED|SUCCESS|FAILURE)`,
			`Found\s+\d+\s+(error|warning|problem)`, `Successfully\s+(installed|built|deployed)`, `added\s+\d+\s+package`,
			`removed\s+\d+\s+package`, `audited\s+\d+\s+package`, `Compilation\s+(finished|succeeded|failed)`, `Total\s+time:.*`,
			`Results:.*`, `Tests\s+run:.*`, `FAILED\s+tests`, `===\s*FAILURES\s*===`, `===\s*ERRORS\s*===`, `---\s*FAILED\s+---`,
			`^ok\s+\S+\t`, `^FAIL\t\S+`, `^\?\s+\S+\t\[no test files\]`, `^test result:\s+`,
			`^(?:#|ℹ)\s+(?:tests|pass|fail|skipped)\s+\d+`} {
			r.summaryPats = append(r.summaryPats, c(p, reI))
		}
		for _, p := range []string{`^\s*Compiling\s+.*\.\.\.\s*$`, `^\s*Building\s+.*\.\.\.\s*$`, `^\s*Generating\s+.*\.\.\.\s*$`,
			`^\s*Running\s+.*\.\.\.\s*$`, `^\s*Downloading\s+.*`, `^\s*Collecting\s+.*`, `^\s*Using cached\s+.*`,
			`^\s*Requirement already satisfied.*`, `^\s*Building wheels?\s+.*`, `^\s*Created wheel\s+.*`,
			`^\s*Stored in directory:.*`, `^\s*Resolving dependencies?\s+.*`, `^\s*Installing collected packages?\s+.*`,
			`^\s*Preparing metadata?\s+.*`, `^\s*Downloading.*\.whl`, `^\s*\[=*>\s*\]\s*\d+%`, `^\s*\[=\s*\]\s*\d+%`,
			`^\s*\d+%\|.*\|`, `^\s*=>\s*`, `^\s*\.+\s*$`, `^\s*collecting\s*\.\.\.\s*$`, `^\s*running\s+\d+.*`,
			`PASSED\s*$`, `SKIPPED\s*$`, `XFAIL\s*$`, `XPASS\s*$`, `^\s+Compiling\s+\S+\s+v\S+`, "^\\s+Running\\s+`?unittests`?",
			"^\\s+Running\\s+`?target", `^#\d+\s+`, `^#[\d.]+\s+`, `^\s*⸨\s*⸩\s*`, `^\s*=== (?:RUN|PAUSE|CONT)\s+`,
			`^\s*--- (?:PASS|SKIP):\s+`, `^test .+? \.\.\. (?:ok|ignored)\s*$`, `^\s*(?:✔|ok \d+ -)\s+`} {
			r.progressPats = append(r.progressPats, c(p, reI))
		}
		r.normalize = c(`\d+:\d+(?::\d+)?`, 0)
		r.bareNum = c(`(?<!\[E)\b\d+\b`, 0)
		r.hex = c(`\b0x[0-9a-fA-F]+\b`, 0)
		r.tbFile = c(`^\s+File `, 0)
		r.pkgNoise = c(`^(?:\s*(?:Collecting|Downloading|Using cached|Requirement already satisfied|`+
			`Preparing metadata|Getting requirements to build|Building wheels?|`+
			`Created wheel|Stored in directory:|Installing build dependencies|`+
			`Installing collected packages|Resolved \d+ package|Prepared \d+ package|`+
			`Uninstalled \d+ package|Downloaded \d+ package|`+
			`Progress: resolved|Packages: [+-]|Resolving packages|Fetching packages|`+
			`Linking dependencies|Building fresh packages|Already downloaded:|`+
			"==> (?:Downloading|Pouring|Fetching|Installing|Cleaning up|Running `brew cleanup`)|"+
			`reify:|idealTree:|sill |http fetch|⸨|[+]{5,}|[#]{5,}|[━─=]{5,}))`, reI)
		r.pkgSummary = c(`(?:Successfully installed|Installed \d+ package|added \d+ package|`+
			`removed \d+ package|changed \d+ package|audited \d+ package|`+
			`up to date|found \d+ vulnerabilit|Done in \d|==> Summary|==> Caveats|`+
			`Already up-to-date|🍺)`, reI)
		if firstErr == nil {
			ptBuildRe = r
		}
	})
	return ptBuildRe
}

func ptSearchAny(pats []*regexp2.Regexp, s string) bool {
	for _, p := range pats {
		if pySearch(p, s) != nil {
			return true
		}
	}
	return false
}

// ptGateOrNone is emit_safety_gate.gate_or_none ("" = None).
func ptGateOrNone(re *ptEmitRe, original, compressed, feature, tool, command string, exitCode *int64, requireExpand bool) string {
	if compressed == "" || compressed == original {
		return ""
	}
	if ok, _ := ptClassifyOutput(re, original, compressed, feature, tool, command, exitCode, requireExpand); ok {
		return compressed
	}
	return ""
}

// ptCompressPackageInstall is command_compress_extra.compress_package_install ("" = None).
func ptCompressPackageInstall(br *ptBuildRegexps, vis *ptVisRegexps, gre *ptGitRegexps, output string) string {
	lines := pySplitlines(output)
	if len(lines) < 15 {
		return ""
	}
	var kept []string
	dropped, first, last := 0, 0, 0
	caveats := false
	for i, ln := range lines {
		idx := i + 1
		st := pyStrip(ln)
		if st == "" {
			caveats = false
			continue
		}
		if strings.HasPrefix(st, "==> Caveats") {
			caveats = true
			kept = append(kept, ln)
			continue
		}
		if caveats {
			if strings.HasPrefix(st, "==>") {
				caveats = false
			} else {
				kept = append(kept, ln)
				continue
			}
		}
		if ptIsImportantLine(vis, gre, ln) || pySearch(br.pkgSummary, ln) != nil {
			kept = append(kept, ln)
			continue
		}
		if pyMatch(br.pkgNoise, ln) != nil {
			if dropped == 0 {
				first = idx
			}
			last = idx
			dropped++
			continue
		}
		kept = append(kept, ln)
	}
	if dropped < 8 {
		return ""
	}
	result := fmt.Sprintf("[package install: %d download/progress lines collapsed (lines %d-%d)]", dropped, first, last) +
		"\n" + strings.Join(kept, "\n")
	if float64(pyStrLen(result)) < float64(pyStrLen(output))*0.85 {
		return result
	}
	return ""
}

// ptCompressBuildCommand is command_compress_extra.compress_build_command
// ("" = None); ok=false for a structured compressor this port lacks.
func ptCompressBuildCommand(br *ptBuildRegexps, vis *ptVisRegexps, gre *ptGitRegexps, eg *ptEmitRe, command, output string) (string, bool) {
	toks, err := ptShlexSplit(command)
	if err != nil {
		return "", true
	}
	switch ptExtraDetect(toks) {
	case "pkg_install":
		res := ptCompressPackageInstall(br, vis, gre, output)
		if res == "" {
			return "", true
		}
		feat := ptFeatureForCommand(command, output)
		if feat == "" {
			feat = "pkg_install"
		}
		return ptGateOrNone(eg, output, res, feat, "Bash", command, nil, false), true
	case "terraform_plan", "gh_run_log", "mypy":
		return "", false
	}
	if p := ptExtractPrimaryTokens(toks); len(p) >= 2 && ptLastSlash(p[0]) == "npm" && ptIn(p[1], "install", "ci") {
		return ptCompressPackageInstall(br, vis, gre, output), true
	}
	return "", true
}

func ptLastSlash(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

func ptCollapseIdenticalRuns(lines []string) []string {
	var out []string
	for i := 0; i < len(lines); {
		run := 1
		for i+run < len(lines) && lines[i+run] == lines[i] {
			run++
		}
		if run > 1 {
			out = append(out, fmt.Sprintf("%s  [%d identical lines collapsed]", lines[i], run))
		} else {
			out = append(out, lines[i])
		}
		i += run
	}
	return out
}

func ptCollapseNearIdenticalWarnings(br *ptBuildRegexps, lines []string) []string {
	if len(lines) < 3 {
		return append([]string(nil), lines...)
	}
	lit := func(s string) func(*regexp2.Match) string { return func(*regexp2.Match) string { return s } }
	norm := func(ln string) string {
		s := pySub(br.normalize, ln, lit("N:N"), 0)
		s = pySub(br.bareNum, s, lit("N"), 0)
		s = pySub(br.hex, s, lit("0xADDR"), 0)
		return pyStrip(s)
	}
	var out []string
	for i := 0; i < len(lines); {
		cur := lines[i]
		if !strings.Contains(strings.ToLower(cur), "warning") {
			out = append(out, cur)
			i++
			continue
		}
		nc := norm(cur)
		run := 1
		for i+run < len(lines) && strings.Contains(strings.ToLower(lines[i+run]), "warning") && norm(lines[i+run]) == nc {
			run++
		}
		if run > 1 {
			out = append(out, fmt.Sprintf("%s  [+%d near-identical warnings (%d lines collapsed in lines %d-%d)]", cur, run-1, run-1, i+2, i+run))
		} else {
			out = append(out, cur)
		}
		i += run
	}
	return out
}

func ptCollapseTracebackFrames(br *ptBuildRegexps, lines []string) []string {
	var out []string
	n := len(lines)
	for i := 0; i < n; {
		if !strings.Contains(lines[i], "Traceback (most recent call last)") {
			out = append(out, lines[i])
			i++
			continue
		}
		header := lines[i]
		i++
		var frames [][]string
		for i < n && pyMatch(br.tbFile, lines[i]) != nil {
			frame := []string{lines[i]}
			i++
			for i < n && (strings.HasPrefix(lines[i], " ") || strings.HasPrefix(lines[i], "\t")) && pyMatch(br.tbFile, lines[i]) == nil {
				frame = append(frame, lines[i])
				i++
			}
			frames = append(frames, frame)
		}
		out = append(out, header)
		if len(frames) > 3 {
			out = append(out, frames[0]...)
			for _, f := range frames[len(frames)-2:] {
				out = append(out, f...)
			}
			out = append(out, fmt.Sprintf("  ... [%d traceback frames dropped] ...", len(frames)-3))
		} else {
			for _, f := range frames {
				out = append(out, f...)
			}
		}
	}
	return out
}

// ptBuildCompress is build_output_compress.compress(command, output) ("" =
// None); ok=false when this port is not sure.
func ptBuildCompress(command, output string) (string, bool) {
	br, vis, gre, eg := ptBuildRegex(), ptVisRegex(), ptGitRegex(), ptEmitGateRegex()
	creds := ptCredentialPatterns()
	if br == nil || vis == nil || gre == nil || eg == nil || creds == nil {
		return "", false
	}
	if output == "" {
		return "", true
	}
	lines := pySplitlines(output)
	if len(lines) < 25 {
		return "", true
	}
	isCred := func(ln string) bool { return rdMayContainCredentials(ln) && ptSearchAny(creds, ln) }
	structured, ok := ptCompressBuildCommand(br, vis, gre, eg, command, output)
	if !ok {
		return "", false
	}
	if structured != "" && pyStrLen(structured) < pyStrLen(output) {
		have := map[string]bool{}
		for _, l := range pySplitlines(structured) {
			have[l] = true
		}
		var missing []string
		for _, ln := range lines {
			if isCred(ln) && !have[ln] {
				missing = append(missing, ln)
			}
		}
		if len(missing) > 0 {
			structured += "\n" + strings.Join(missing, "\n")
		}
		if pyStrLen(structured) < pyStrLen(output) {
			return structured, true
		}
	}
	var kept, errs, sums, preserved []string
	errSeen, sumSeen := map[string]bool{}, map[string]bool{}
	noise, nFirst, nLast := 0, 0, 0
	for i, line := range lines {
		idx := i + 1
		cred := isCred(line)
		if cred {
			preserved = append(preserved, line)
		}
		if ptSearchAny(br.errPats, line) || ptIsErrorOrFailureLine(vis, line, false, false) {
			if !errSeen[line] {
				errSeen[line] = true
				errs = append(errs, line)
			}
		}
		if !cred && ptSearchAny(br.progressPats, line) {
			if noise == 0 {
				nFirst = idx
			}
			nLast = idx
			noise++
			continue
		}
		kept = append(kept, line)
		if ptSearchAny(br.summaryPats, line) && !sumSeen[line] {
			sumSeen[line] = true
			sums = append(sums, line)
		}
	}
	collapsed := ptCollapseTracebackFrames(br, ptCollapseNearIdenticalWarnings(br, ptCollapseIdenticalRuns(kept)))
	identicalHeader := func(s string) string {
		if strings.Contains(s, "identical lines collapsed]") && !strings.Contains(s, "(lines ") {
			return fmt.Sprintf("[build output: identical lines collapsed (lines 1-%d)]\n", len(lines)) + s
		}
		return s
	}
	if float64(len(collapsed)) >= float64(len(lines))*0.85 && float64(noise) < float64(len(lines))*0.10 {
		result := strings.Join(collapsed, "\n")
		inCollapsed := map[string]bool{}
		for _, l := range collapsed {
			inCollapsed[l] = true
		}
		var appended []string
		appendedSet := map[string]bool{}
		for _, group := range [][]string{preserved, errs, sums} {
			for _, l := range group {
				if !inCollapsed[l] && !appendedSet[l] {
					appendedSet[l] = true
					appended = append(appended, l)
				}
			}
		}
		if len(appended) > 0 {
			result += "\n" + strings.Join(appended, "\n")
		}
		if result != output && pyStrLen(result) < pyStrLen(output) {
			return ptGateOrNone(eg, output, identicalHeader(result), "build_output_compress", "Bash", command, nil, false), true
		}
		return "", true
	}
	const headN, tailN = 20, 20
	marker := -1
	var parts []string
	if len(collapsed) <= headN+tailN {
		parts = append(parts, collapsed...)
	} else {
		middle := collapsed[headN : len(collapsed)-tailN]
		parts = append(parts, collapsed[:headN]...)
		if len(middle) > 50 {
			marker = len(parts)
			parts = append(parts, "")
		} else {
			parts = append(parts, middle...)
		}
		parts = append(parts, collapsed[len(collapsed)-tailN:]...)
	}
	cur := map[string]bool{}
	for _, p := range parts {
		cur[p] = true
	}
	for _, group := range [][]string{errs, sums, preserved} {
		for _, l := range group {
			if !cur[l] {
				parts = append(parts, l)
				cur[l] = true
			}
		}
	}
	if marker >= 0 {
		visible := map[string]bool{}
		for _, p := range parts {
			if p != "" {
				visible[pyStrip(p)] = true
			}
		}
		var hidden []int
		for i, raw := range lines {
			if st := pyStrip(raw); st != "" && !visible[st] {
				hidden = append(hidden, i+1)
			}
		}
		cnt, lo, hi := len(collapsed)-headN-tailN, headN+1, len(lines)-tailN
		if len(hidden) > 0 {
			cnt, lo, hi = len(hidden), hidden[0], hidden[len(hidden)-1]
		}
		parts[marker] = fmt.Sprintf("... [%d more lines (lines %d-%d), repetition collapsed] ...", cnt, lo, hi)
	}
	if noise > 0 {
		parts = append([]string{fmt.Sprintf("[build output: %d progress lines collapsed (lines %d-%d)]", noise, nFirst, nLast)}, parts...)
	}
	compressed := identicalHeader(strings.Join(parts, "\n"))
	if pyStrLen(compressed) >= pyStrLen(output) {
		return "", true
	}
	return ptGateOrNone(eg, output, compressed, "build_output_compress", "Bash", command, nil, false), true
}

// ptEchoBoundaryPreserved is post_run_classify.echo_boundary_preserved;
// ok=false when this port is not sure.
func ptEchoBoundaryPreserved(command, raw, compressed string) (bool, bool) {
	stmts, okSplit := ptSplitStatements(command)
	if !okSplit || len(stmts) == 0 {
		return true, true
	}
	boundary, ok := ptEchoBoundary(stmts)
	if !ok {
		return false, false
	}
	if boundary == "" {
		return true, true
	}
	return ptIn(boundary, pySplitlines(raw)...) && ptIn(boundary, pySplitlines(compressed)...), true
}

var (
	ptBuildHandlerOnce              sync.Once
	ptFoundNErrorsRe, ptErrHeaderRe *regexp2.Regexp
)

var ptBuildCleanSummary = []string{"found 0 error", "0 errors", "0 warnings", "no errors", "no warnings", "0 problems"}
var ptBuildSummaryKW = []string{"compiled successfully", "built in", "build finished", "build completed", "done in", "errors",
	"warnings", "bundled ", "chunk ", "emitted ", "hash:", "version:"}

// ptCompressBuildPattern is bash_compress._compress_build (the read-only
// "build" pattern); ok=false when its regexps are unavailable.
func ptCompressBuildPattern(output string) (string, bool) {
	ptBuildHandlerOnce.Do(func() {
		ptFoundNErrorsRe, _ = pyCompile(`^found\s+\d+\s+(error|warning|problem)s?`, reI)
		ptErrHeaderRe, _ = pyCompile(`^(errors?\s+files?|errors?\s+warnings?)$`, reI)
	})
	if ptFoundNErrorsRe == nil || ptErrHeaderRe == nil {
		return "", false
	}
	lines := pySplitlines(output)
	if len(lines) < 20 {
		return output, true
	}
	var errs, sums []string
	for _, raw := range lines {
		st := pyStrip(raw)
		if st == "" {
			continue
		}
		low := strings.ToLower(st)
		if ptHasPrefixAny(low, ptBuildCleanSummary) || pyMatch(ptFoundNErrorsRe, low) != nil || pyMatch(ptErrHeaderRe, low) != nil {
			sums = append(sums, st)
			continue
		}
		if ptContainsAny(low, "error", "warning", "failed", "fatal") {
			errs = append(errs, st)
			if len(errs) > 80 {
				break
			}
		} else if ptContainsAny(low, ptBuildSummaryKW...) {
			sums = append(sums, st)
		}
	}
	if len(errs) == 0 && len(sums) == 0 {
		return output, true
	}
	var parts []string
	if len(errs) > 0 {
		parts = append(parts, fmt.Sprintf("%d error/warning lines:", len(errs)))
		parts = append(parts, errs[:min(40, len(errs))]...)
		if len(errs) > 40 {
			parts = append(parts, fmt.Sprintf("... (%d more errors/warnings)", len(errs)-40))
		}
	}
	if len(sums) > 0 {
		parts = append(parts, "")
		parts = append(parts, sums[max(0, len(sums)-5):]...)
	}
	return strings.Join(parts, "\n"), true
}

func ptContainsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// ptIsPackageInstaller: the commands command_compress_extra routes to
// compress_package_install.
func ptIsPackageInstaller(command string) bool {
	toks, err := ptShlexSplit(command)
	if err != nil {
		return false
	}
	if ptExtraDetect(toks) == "pkg_install" {
		return true
	}
	p := ptExtractPrimaryTokens(toks)
	return len(p) >= 2 && ptLastSlash(p[0]) == "npm" && ptIn(p[1], "install", "ci")
}

type ptBuildJob struct {
	archive     bool // archive_original runs (compression helped by 10%+)
	sid, key    string
	candidate   string // the emitted output; "" = None (raw stands)
	feature     string
	logCommand  string
	cleaned     string
	stdout      string
	removedToks int64
}

// ptBuildPlan plans _try_build_output_compress(command, stdout); ok=false
// hands off.
func ptBuildPlan(command, stdout, sessionEnv string) (*ptBuildJob, bool) {
	vis, eg := ptVisRegex(), ptEmitGateRegex()
	if vis == nil || eg == nil || !ptErrGateRegex() {
		return nil, false
	}
	cleaned := ptStripANSI(stdout)
	if pyCaseRisky(cleaned) || pyUnicodeRisky(cleaned) {
		return nil, false
	}
	j := &ptBuildJob{cleaned: cleaned, stdout: stdout}
	compressed, ok := ptBuildCompress(command, cleaned)
	if !ok {
		return nil, false
	}
	if compressed == "" || compressed == cleaned {
		return j, true
	}
	if kept, ok := ptEchoBoundaryPreserved(command, cleaned, compressed); !ok {
		return nil, false
	} else if !kept {
		return j, true
	}
	if orig := ptEstimateTokens(cleaned); orig > 0 && 1.0-float64(ptEstimateTokens(compressed))/float64(orig) < 0.10 {
		return j, true
	}
	sid := sessionEnv
	if sid == "" {
		sid = "unknown"
	}
	if !ptSessionIDOK(sid) {
		return nil, false
	}
	j.archive, j.sid = true, sid
	j.key = ptSHA256Hex(sessionEnv + "|" + command + "|" + stdout)[:16]
	expand, ok := ptExpandCommand(j.key)
	if !ok {
		return nil, false
	}
	if _, ok := redactCredentials(stdout, false); !ok {
		return nil, false
	}
	withPointer := ptBuildArchivePointer(compressed, pyStrLen(stdout), expand)
	pointerOnly := ptBuildArchivePointer("", pyStrLen(stdout), expand)
	cand := ptEnforceBaselineSafe(vis, withPointer, stdout, true, pointerOnly, false, 2206)
	feat := ptFeatureForCommand(command, cleaned)
	if feat == "" {
		feat = "build_output_compress"
	}
	j.feature = feat
	j.candidate = ptGateOrNone(eg, stdout, cand, feat, "Bash", command, nil, true)
	if j.candidate == "" {
		return j, true
	}
	red, ok := redactCredentials(command, false)
	if !ok {
		return nil, false
	}
	j.logCommand = pyHead(red, 100)
	j.removedToks = max(0, ptTokensOf(stdout)-ptTokensOf(j.candidate))
	if !ptCompressionLogSure() {
		return nil, false
	}
	return j, true
}

// run archives the original and logs the event; it returns the emitted
// output, or "" when raw stdout stands (the caller then writes the
// not_read_only coverage row).
func (j *ptBuildJob) run(r *ptRun, covSID string) string {
	if !j.archive {
		return ""
	}
	r.redactStatus()
	if !ptArchiveOriginal(r.snap, j.sid, j.key, j.stdout) || j.candidate == "" {
		return ""
	}
	ptLogCompressionEvent(r.snap, ptCompressionEvent{feature: j.feature, sessionID: covSID, commandPattern: j.logCommand,
		tier: "measured", verified: true, qualityPreserved: true,
		originalTokens: ptEstimateTokens(j.cleaned), compressedTokens: ptEstimateTokens(j.candidate)})
	return j.candidate
}
