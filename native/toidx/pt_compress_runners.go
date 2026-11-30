package main

// pt_compress_runners.go: bash_compress slice 5a, the test-runner family of
// bash_compress.compress(): the "pytest" pattern (_compress_pytest with
// go_cargo_test_compress for go/cargo/node --test) and "jest"
// (_compress_jest).

import (
	"fmt"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

type ptRunnerRegexps struct {
	goRun, goPass, goSkip, goFail, goPkgOK, goPkgFail, goPkgNoTest, goTestFileLine, goFailureSignal *regexp2.Regexp
	cargoRunning, cargoOK, cargoIgnored, cargoFailed, cargoResult, cargoDocHeader, cargoRunningBin  *regexp2.Regexp
	cargoErrorSignal                                                                                *regexp2.Regexp
	nodeTapVersion, nodeTapPlan, nodeTapSubtest, nodeTapOK, nodeTapFail                             *regexp2.Regexp
	nodeSpecOK, nodeSpecFail, nodeSpecSuite, nodeSummary, nodeYamlPassKey                           *regexp2.Regexp
}

var (
	ptRunnerOnce sync.Once
	ptRunnerRe   *ptRunnerRegexps
)

func ptRunnerRegex() *ptRunnerRegexps {
	ptRunnerOnce.Do(func() {
		var firstErr error
		c := func(p string) *regexp2.Regexp {
			re, err := pyCompile(p, 0)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptRunnerRegexps{
			goRun:           c(`^\s*=== (?:RUN|PAUSE|CONT)\s+`),
			goPass:          c(`^\s*--- PASS:\s+`),
			goSkip:          c(`^\s*--- SKIP:\s+`),
			goFail:          c(`^\s*--- FAIL:\s+`),
			goPkgOK:         c(`^ok\s+\S+\t`),
			goPkgFail:       c(`^FAIL\t\S+`),
			goPkgNoTest:     c(`^\?\s+\S+\t\[no test files\]`),
			goTestFileLine:  c(`^\s+\S+_test\.go:\d+:`),
			goFailureSignal: c(`(?:^panic:|^fatal error:|^goroutine \d+|WARNING:\s*DATA RACE|\[build failed\]|\[setup failed\])`),

			cargoRunning:     c(`^running \d+ tests?\s*$`),
			cargoOK:          c(`^test .+? \.\.\. ok(?:\s+\(compile fail\))?\s*$`),
			cargoIgnored:     c(`^test .+? \.\.\. ignored(?:,\s*.*)?\s*$`),
			cargoFailed:      c(`^test .+? \.\.\. FAILED\s*$`),
			cargoResult:      c(`^test result:\s+`),
			cargoDocHeader:   c(`^\s*Doc-tests\s+\S+`),
			cargoRunningBin:  c("^\\s*Running\\s+(?:unittests|tests/|`?target)"),
			cargoErrorSignal: c(`(?:^error(?:\[E\d+\])?:|^Caused by:|panicked at|fatal runtime error:|SIGABRT|SIGSEGV|SIGKILL|test result:\s*FAILED)`),

			nodeTapVersion:  c(`^TAP version \d+\s*$`),
			nodeTapPlan:     c(`^\s*1\.\.\d+\s*$`),
			nodeTapSubtest:  c(`^\s*# Subtest:\s+`),
			nodeTapOK:       c(`^\s*ok \d+\s+-\s+`),
			nodeTapFail:     c(`^\s*not ok \d+\s+-\s+`),
			nodeSpecOK:      c(`^\s*[✔✓]\s+`),
			nodeSpecFail:    c(`^\s*[✖✗]\s+`),
			nodeSpecSuite:   c(`^\s*▶\s+`),
			nodeSummary:     c(`^(?:#|ℹ)\s+(?:tests|suites|pass|fail|cancelled|skipped|todo|duration_ms)\s+\S+`),
			nodeYamlPassKey: c(`^\s+(?:duration_ms|type):\s+`),
		}
		if firstErr == nil {
			ptRunnerRe = r
		}
	})
	return ptRunnerRe
}

func ptMatches(s string, res ...*regexp2.Regexp) bool {
	for _, re := range res {
		if pyMatch(re, s) != nil {
			return true
		}
	}
	return false
}

// ptIsNodeTestArgs is go_cargo_test_compress.is_node_test_args.
func ptIsNodeTestArgs(args []string) bool {
	for _, t := range args {
		if t == "--" {
			return false
		}
		if t == "--test" {
			return true
		}
		if !strings.HasPrefix(t, "-") {
			return false
		}
	}
	return false
}

// ptDetectRunner is go_cargo_test_compress.detect_runner ("" = None).
func ptDetectRunner(command string) string {
	if pyStrip(command) == "" {
		return ""
	}
	toks, err := ptShlexSplit(command)
	if err != nil || len(toks) == 0 {
		return ""
	}
	var stage []string
	for _, t := range toks {
		if ptIn(t, "|", "&&", "||", ";") {
			break
		}
		stage = append(stage, t)
	}
	if len(stage) == 0 {
		return ""
	}
	idx := 0
	if stage[idx] == "env" {
		idx++
	}
	for idx < len(stage) && strings.Contains(stage[idx], "=") && !strings.HasPrefix(stage[idx], "-") {
		idx++
	}
	if idx >= len(stage) {
		return ""
	}
	cmd := stage[idx]
	if i := strings.LastIndex(cmd, "/"); i >= 0 {
		cmd = cmd[i+1:]
	}
	sub := ""
	if idx+1 < len(stage) {
		sub = stage[idx+1]
	}
	switch {
	case cmd == "go" && sub == "test":
		return "go"
	case cmd == "cargo" && sub == "test":
		return "cargo"
	case cmd == "node" && ptIsNodeTestArgs(stage[idx+1:]):
		return "node"
	}
	return ""
}

// ptCompressGoTest is compress_go_test ("" = None).
func ptCompressGoTest(re *ptRunnerRegexps, output string) string {
	lines := pySplitlines(pyStrip(output))
	if len(lines) < 15 {
		return ""
	}
	marker := false
	for _, ln := range lines {
		if ptMatches(ln, re.goRun, re.goPass, re.goFail, re.goPkgOK, re.goPkgFail) {
			marker = true
			break
		}
	}
	if !marker {
		return ""
	}
	passed, skipped, failed := 0, 0, 0
	var pkgSummaries, kept, pendingLogs []string
	pendingRun, hasRun, inLog := "", false, false
	flush := func(includeRun bool) {
		if includeRun && hasRun {
			kept = append(kept, pendingRun)
		}
		kept = append(kept, pendingLogs...)
		pendingRun, hasRun, pendingLogs, inLog = "", false, nil, false
	}
	for _, ln := range lines {
		switch {
		case pyMatch(re.goRun, ln) != nil:
			if len(pendingLogs) > 0 {
				flush(true)
			}
			pendingRun, hasRun, inLog = ln, true, false
		case pyMatch(re.goPass, ln) != nil:
			passed++
			pendingRun, hasRun, pendingLogs, inLog = "", false, nil, false
		case pyMatch(re.goSkip, ln) != nil:
			skipped++
			pendingRun, hasRun, pendingLogs, inLog = "", false, nil, false
		case pyMatch(re.goFail, ln) != nil:
			failed++
			flush(false)
			kept = append(kept, ln)
		case ptMatches(ln, re.goPkgOK, re.goPkgFail, re.goPkgNoTest):
			if len(pendingLogs) > 0 {
				flush(true)
			} else {
				pendingRun, hasRun, inLog = "", false, false
			}
			pkgSummaries = append(pkgSummaries, ln)
		case pyStrip(ln) == "PASS" || pyStrip(ln) == "FAIL":
			if len(pendingLogs) > 0 {
				flush(true)
			} else {
				pendingRun, hasRun, inLog = "", false, false
			}
		case hasRun && pySearch(re.goFailureSignal, ln) == nil &&
			(pyMatch(re.goTestFileLine, ln) != nil ||
				(inLog && (strings.HasPrefix(ln, " ") || strings.HasPrefix(ln, "\t")) && pyStrip(ln) != "")):
			pendingLogs = append(pendingLogs, ln)
			inLog = true
		default:
			flush(true)
			kept = append(kept, ln)
		}
	}
	if len(pendingLogs) > 0 {
		flush(true)
	}
	if passed == 0 && skipped == 0 {
		return ""
	}
	var header []string
	if passed > 0 {
		header = append(header, fmt.Sprintf("%d passed", passed))
	}
	if failed > 0 {
		header = append(header, fmt.Sprintf("%d failed", failed))
	}
	if skipped > 0 {
		header = append(header, fmt.Sprintf("%d skipped", skipped))
	}
	var parts []string
	if len(header) > 0 {
		parts = append(parts, "go test: "+strings.Join(header, ", "))
	}
	if len(kept) > 0 {
		parts = append(parts, strings.Join(kept, "\n"))
	}
	if len(pkgSummaries) > 0 {
		parts = append(parts, strings.Join(pkgSummaries, "\n"))
	}
	result := strings.Join(parts, "\n\n")
	if result == "" || pyStrLen(result) >= pyStrLen(output) {
		return ""
	}
	return result
}

// ptCompressCargoTest is compress_cargo_test ("" = None).
func ptCompressCargoTest(re *ptRunnerRegexps, output string) string {
	lines := pySplitlines(pyStrip(output))
	if len(lines) < 15 {
		return ""
	}
	hasResult, hasRun := false, false
	for _, ln := range lines {
		if pyMatch(re.cargoResult, ln) != nil {
			hasResult = true
		}
		if ptMatches(ln, re.cargoRunning, re.cargoOK, re.cargoFailed) {
			hasRun = true
		}
	}
	if !hasResult || !hasRun {
		return ""
	}
	okCount, ignored := 0, 0
	var failedTests, results, kept []string
	errSignal, inFailures := false, false
	suite, suiteEmitted := "", true
	for _, ln := range lines {
		if !inFailures && ptMatches(ln, re.cargoRunningBin, re.cargoDocHeader) {
			suite, suiteEmitted = pyStrip(ln), false
			continue
		}
		if !inFailures && pyMatch(re.cargoRunning, ln) != nil {
			continue
		}
		if !inFailures && pyMatch(re.cargoOK, ln) != nil {
			okCount++
			continue
		}
		if !inFailures && pyMatch(re.cargoIgnored, ln) != nil {
			ignored++
			continue
		}
		if pyMatch(re.cargoFailed, ln) != nil {
			failedTests = append(failedTests, ln)
			errSignal = true
			continue
		}
		if pyStrip(ln) == "failures:" {
			inFailures, errSignal = true, true
			kept = append(kept, ln)
			continue
		}
		if pyMatch(re.cargoResult, ln) != nil {
			inFailures, suiteEmitted = false, true
			if strings.Contains(ln, "FAILED") {
				errSignal = true
			}
			if suite != "" {
				results = append(results, "["+suite+"] "+ln)
			} else {
				results = append(results, ln)
			}
			continue
		}
		if inFailures {
			kept = append(kept, ln)
			continue
		}
		if pyStrip(ln) == "" {
			continue
		}
		if pySearch(re.cargoErrorSignal, ln) != nil {
			errSignal = true
			if suite != "" && !suiteEmitted {
				kept = append(kept, "["+suite+"]")
				suiteEmitted = true
			}
		}
		kept = append(kept, ln)
	}
	if okCount == 0 && ignored == 0 {
		return ""
	}
	if len(results) == 0 && len(failedTests) == 0 && len(kept) == 0 {
		return ""
	}
	note := fmt.Sprintf("cargo test: %d ok", okCount)
	if ignored > 0 {
		note += fmt.Sprintf(", %d ignored", ignored)
	}
	if len(failedTests) > 0 {
		note += fmt.Sprintf(", %d FAILED", len(failedTests))
	} else if errSignal {
		note += " (errors/abort)"
	}
	parts := []string{note}
	for _, p := range [][]string{failedTests, kept, results} {
		if len(p) > 0 {
			parts = append(parts, strings.Join(p, "\n"))
		}
	}
	result := strings.Join(parts, "\n\n")
	if result == "" || pyStrLen(result) >= pyStrLen(output) {
		return ""
	}
	return result
}

// ptCompressNodeTest is compress_node_test ("" = None).
func ptCompressNodeTest(re *ptRunnerRegexps, output string) string {
	lines := pySplitlines(pyStrip(output))
	if len(lines) < 15 {
		return ""
	}
	var summary []string
	anyFail := false
	for _, ln := range lines {
		if pyMatch(re.nodeSummary, ln) != nil {
			summary = append(summary, ln)
		}
		if ptMatches(ln, re.nodeTapFail, re.nodeSpecFail) {
			anyFail = true
		}
	}
	if len(summary) < 2 {
		return ""
	}
	passed := 0
	var kept []string
	n := len(lines)
	for i := 0; i < n; {
		ln := lines[i]
		if pyMatch(re.nodeSummary, ln) != nil {
			i++
			continue
		}
		if pyMatch(re.nodeTapOK, ln) != nil {
			passed++
			i++
			if i < n && pyStrip(lines[i]) == "---" {
				j := i + 1
				yamlOnly := true
				for j < n && pyStrip(lines[j]) != "..." {
					if pyMatch(re.nodeYamlPassKey, lines[j]) == nil {
						yamlOnly = false
						break
					}
					j++
				}
				if yamlOnly && j < n && pyStrip(lines[j]) == "..." {
					i = j + 1
				}
			}
			continue
		}
		if pyMatch(re.nodeSpecOK, ln) != nil {
			passed++
			i++
			continue
		}
		if !anyFail && ptMatches(ln, re.nodeTapVersion, re.nodeTapPlan, re.nodeTapSubtest, re.nodeSpecSuite) {
			i++
			continue
		}
		if anyFail && ptMatches(ln, re.nodeTapVersion, re.nodeTapPlan) {
			i++
			continue
		}
		if anyFail && pyMatch(re.nodeTapSubtest, ln) != nil {
			if i+1 < n && pyMatch(re.nodeTapOK, lines[i+1]) != nil {
				i++
				continue
			}
		}
		if pyStrip(ln) == "" {
			if len(kept) > 0 && kept[len(kept)-1] != "" {
				kept = append(kept, "")
			}
			i++
			continue
		}
		kept = append(kept, ln)
		i++
	}
	for len(kept) > 0 && kept[len(kept)-1] == "" {
		kept = kept[:len(kept)-1]
	}
	if passed == 0 {
		return ""
	}
	var parts []string
	if len(kept) > 0 {
		parts = append(parts, strings.Join(kept, "\n"))
	}
	parts = append(parts, strings.Join(summary, "\n"))
	result := strings.Join(parts, "\n\n")
	if result == "" || pyStrLen(result) >= pyStrLen(output) {
		return ""
	}
	return result
}

// ptCompressForCommand is go_cargo_test_compress.compress_for_command ("" = None).
func ptCompressForCommand(re *ptRunnerRegexps, output, command string) string {
	switch ptDetectRunner(command) {
	case "go":
		return ptCompressGoTest(re, output)
	case "cargo":
		return ptCompressCargoTest(re, output)
	case "node":
		return ptCompressNodeTest(re, output)
	}
	return ""
}

var ptPytestSummaryKW = []string{"passed", "passing", "failed", "failing", "error", "pending", "skipped",
	"ran ", "build successful", "build failed", "congratulations", "ok |", "pass,", "fail,"}

// ptCompressPytest is bash_compress._compress_pytest.
func ptCompressPytest(re *ptRunnerRegexps, output, command string) string {
	lines := pySplitlines(pyStrip(output))
	if len(lines) == 0 || len(lines) < 15 {
		return output
	}
	if s := ptCompressForCommand(re, output, command); s != "" {
		return s
	}
	var block []string
	nonMatch := 0
	tail := lines[max(0, len(lines)-40):]
	for k := len(tail) - 1; k >= 0; k-- {
		stripped := pyStrip(strings.TrimLeft(pyStrip(tail[k]), "="))
		if stripped == "" {
			if len(block) > 0 {
				nonMatch++
				if nonMatch > 5 {
					break
				}
			}
			continue
		}
		low := strings.ToLower(stripped)
		hit := false
		for _, kw := range ptPytestSummaryKW {
			if strings.Contains(low, kw) {
				hit = true
				break
			}
		}
		if hit {
			block = append(block, stripped)
			nonMatch = 0
		} else if len(block) > 0 {
			nonMatch++
			if nonMatch > 5 {
				break
			}
		}
	}
	for a, b := 0, len(block)-1; a < b; a, b = a+1, b-1 {
		block[a], block[b] = block[b], block[a]
	}
	summary := strings.Join(block, "\n")
	var failures []string
	in := false
	for _, ln := range lines {
		if strings.Contains(ln, "FAILURES") || strings.Contains(ln, "ERRORS") {
			in = true
			continue
		}
		if in {
			if strings.HasPrefix(ln, "==========") {
				break
			}
			failures = append(failures, ln)
		}
	}
	if len(failures) > 0 {
		text := strings.Join(failures[:min(30, len(failures))], "\n")
		if len(failures) > 30 {
			text += fmt.Sprintf("\n... (%d more failure lines)", len(failures)-30)
		}
		return summary + "\n\n" + text
	}
	if summary != "" {
		return summary
	}
	return output
}

// ptCompressJest is bash_compress._compress_jest.
func ptCompressJest(output string) string {
	var summary, failures []string
	for _, line := range pySplitlines(pyStrip(output)) {
		st := pyStrip(line)
		switch {
		case strings.Contains(line, "Tests:") || strings.Contains(line, "Test Suites:") || strings.Contains(line, "Time:"):
			summary = append(summary, st)
		case strings.Contains(line, "FAIL") && (strings.Contains(line, "::") || strings.Contains(line, ">")):
			failures = append(failures, st)
		case strings.HasPrefix(st, "Expected:") || strings.HasPrefix(st, "Received:"):
			failures = append(failures, st)
		}
	}
	result := strings.Join(summary, "\n")
	if len(failures) > 0 {
		result += "\n\nFailures:\n" + strings.Join(failures[:min(20, len(failures))], "\n")
	}
	if pyStrip(result) == "" {
		return output
	}
	return result
}
