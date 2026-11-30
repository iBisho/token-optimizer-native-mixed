package main

// pt_compress_extra.go: bash_compress slice 5f, command_compress_extra's
// dedicated compressors (gh run view --log, gh ... list, terraform/tofu
// plan, mypy) and compress_for_pattern, for compress() and the build output
// branch.

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

type ptExtraRegexps struct {
	ghNoise, ghTS, ghFailBody, ghAlert                   *regexp2.Regexp
	tfDetect, tfNoise, tfHdr, tfBlock, tfSummary, tfDiag *regexp2.Regexp
	mypyNote, mypyOverloadHdr, mypyOverloadItem          *regexp2.Regexp
}

var (
	ptExtraOnce sync.Once
	ptExtraRe   *ptExtraRegexps
)

func ptExtraRegex() *ptExtraRegexps {
	ptExtraOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptExtraRegexps{
			ghNoise: c(`(?:##\[(?:group|endgroup)\]|`+
				`Current runner version:|Operating System|Runner Image|GITHUB_TOKEN Permissions|`+
				`Prepare workflow directory|Prepare all required actions|`+
				`Getting action download info|Download action repository|`+
				`Complete job name:|Syncing repository:|Fetching the repository|`+
				`Getting Git version info|Temporarily overriding HOME|`+
				`Adding repository directory to the temporary git global config|`+
				`Checking out the ref|Post job cleanup|Cleaning up orphan processes|`+
				`Cache restored from key|Restoring cache|Saving cache|Post Cache|`+
				`Set up job|Run actions/checkout|Run actions/setup-|Run actions/cache|`+
				`Post Run actions/|Complete job\b)`, reI),
			ghTS:       c(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z\s+`, 0),
			ghFailBody: c(`^\s*(?:E\s+|>\s+|FAILED\s+|___+\s+.+?\s+___+|===+\s+(?:FAILURES|ERRORS)\s+===+)`, 0),
			ghAlert:    c(`\b(?:failure|failed|cancelled|timed_out|action_required|error|changes_requested)\b`, reI),
			tfDetect: c(`(?:Terraform will perform|OpenTofu will perform|Plan:\s+\d+\s+to add|`+
				`No changes\.|Refreshing state\.\.\.|Terraform used the selected providers|`+
				`OpenTofu used the selected providers)`, 0),
			tfNoise: c(`^(?:\s*[\w.\-\[\]"']+:\s*(?:Refreshing state\.\.\.|Reading\.\.\.|Read complete after|Still reading\.\.\.)|`+
				`Acquiring state lock\.|Releasing state lock\.|`+
				`\s*#\s*\(\d+\s+unchanged\s+(?:attributes?|blocks?)\s+hidden\)\s*$)`, 0),
			tfHdr:   c(`^\s*#\s+\S+.*(?:will be|must be|has changed|is tainted)`, 0),
			tfBlock: c(`^\s*(?:[+~-]|-/\+|\+/-)\s+(?:resource|data|module)\s+`, 0),
			tfSummary: c(`^(?:Plan:\s+|No changes\.|Changes to Outputs:|Saved the plan to:|`+
				`Apply complete!|Destroy complete!)`, 0),
			tfDiag:           c(`^[│╷╵]|\b(?:Warning|Error):|^\s*on\s+\S+\s+line\s+\d+`, 0),
			mypyNote:         c(`^.+?:\d+(?::\d+)?:\s+note: (.*)$`, 0),
			mypyOverloadHdr:  c(`^\s*Possible overload variants:\s*$`, reI),
			mypyOverloadItem: c(`^\s*Overload candidate\b`, reI),
		}
		if firstErr == nil {
			ptExtraRe = r
		}
	})
	return ptExtraRe
}

// ptCompressGhRunLog is compress_gh_run_log ("" = None).
func ptCompressGhRunLog(re *ptExtraRegexps, vis *ptVisRegexps, gre *ptGitRegexps, output string) string {
	lines := pySplitlines(output)
	if len(lines) < 25 {
		return ""
	}
	empty := func(*regexp2.Match) string { return "" }
	keys := make([]string, len(lines))
	failing := map[string]bool{}
	group, inGroup := 0, false
	for idx, ln := range lines {
		var key, body string
		if parts := strings.SplitN(ln, "\t", 3); len(parts) == 3 {
			key = "s\x00" + parts[0] + "\t" + parts[1]
			body = pySub(re.ghTS, parts[2], empty, 0)
		} else {
			body = pySub(re.ghTS, ln, empty, 0)
			switch {
			case strings.Contains(ln, "##[group]"):
				group++
				inGroup = true
				key = "g\x00" + strconv.Itoa(group)
			case inGroup:
				key = "g\x00" + strconv.Itoa(group)
				if strings.Contains(ln, "##[endgroup]") {
					inGroup = false
				}
			default:
				key = "l\x00" + strconv.Itoa(idx)
			}
		}
		keys[idx] = key
		if ptIsImportantLine(vis, gre, ln) || pySearch(re.ghFailBody, body) != nil {
			failing[key] = true
		}
	}
	var out []string
	omitted, oStart, oEnd, noise := 0, 0, 0, 0
	flush := func() {
		if omitted > 0 {
			out = append(out, fmt.Sprintf("... [%d CI setup/boilerplate lines omitted (lines %d-%d)] ...", omitted, oStart, oEnd))
			omitted = 0
		}
	}
	for i, ln := range lines {
		idx := i + 1
		switch {
		case failing[keys[i]]:
			flush()
			out = append(out, ln)
		case pySearch(re.ghNoise, ln) != nil:
			if omitted == 0 {
				oStart = idx
			}
			oEnd = idx
			omitted++
			noise++
		default:
			flush()
			out = append(out, ln)
		}
	}
	flush()
	if noise < 5 {
		return ""
	}
	result := strings.Join(out, "\n")
	if float64(pyStrLen(result)) < float64(pyStrLen(output))*0.85 {
		return result
	}
	return ""
}

// ptCompressGhList is compress_gh_list ("" = None).
func ptCompressGhList(re *ptExtraRegexps, vis *ptVisRegexps, gre *ptGitRegexps, output string) string {
	var lines []string
	for _, ln := range pySplitlines(output) {
		if pyStrip(ln) != "" {
			lines = append(lines, ln)
		}
	}
	if len(lines) < 20 {
		return ""
	}
	type row struct {
		n  int
		ln string
	}
	var alerts []string
	var others []row
	for i, ln := range lines[12:] {
		if ptIsErrorOrFailureLine(vis, ln, false, true) || pySearch(re.ghAlert, ln) != nil || pySearch(gre.ghFailRow, ln) != nil {
			alerts = append(alerts, ln)
		} else {
			others = append(others, row{i + 13, ln})
		}
	}
	out := append([]string(nil), lines[:12]...)
	if len(alerts) > 0 {
		out = append(out, fmt.Sprintf("... [%d additional failing/flagged rows preserved] ...", len(alerts)))
		out = append(out, alerts...)
	}
	if len(others) > 0 {
		var ids []string
		for _, r := range others {
			var cols []string
			if strings.Contains(r.ln, "\t") {
				cols = strings.Split(r.ln, "\t")
			} else {
				cols = pyFields(r.ln)
			}
			if len(cols) > 0 {
				ids = append(ids, pyStrip(cols[0]))
			}
		}
		sample := strings.Join(ids[:min(20, len(ids))], ", ")
		suffix := ""
		if len(ids) > 20 {
			suffix = fmt.Sprintf(", ... (+%d more)", len(ids)-20)
		}
		lo, hi := others[0].n, others[len(others)-1].n
		loc := fmt.Sprintf("lines %d-%d", lo, hi)
		if lo == hi {
			loc = fmt.Sprintf("line %d", lo)
		}
		out = append(out, fmt.Sprintf("... plus %d more rows (%s of %d total): %s%s", len(others), loc, len(lines), sample, suffix))
	}
	result := strings.Join(out, "\n")
	if float64(pyStrLen(result)) < float64(pyStrLen(output))*0.85 {
		return result
	}
	return ""
}

// ptCompressTerraformPlan is compress_terraform_plan ("" = None).
func ptCompressTerraformPlan(re *ptExtraRegexps, vis *ptVisRegexps, gre *ptGitRegexps, output string) string {
	lines := pySplitlines(output)
	if len(lines) < 20 || pySearch(re.tfDetect, output) == nil {
		return ""
	}
	var out []string
	noise, nFirst, nLast := 0, 0, 0
	inRes, resIndent, kept := false, 0, 0
	unchanged, known, rFirst, rLast := 0, 0, 0, 0
	inOutputs := false
	flush := func() {
		var parts []string
		if known > 0 {
			parts = append(parts, fmt.Sprintf("%d '(known after apply)'", known))
		}
		if unchanged > 0 {
			parts = append(parts, fmt.Sprintf("%d unchanged attributes", unchanged))
		}
		if len(parts) > 0 {
			loc := ""
			if rFirst != 0 {
				loc = fmt.Sprintf(", lines %d-%d", rFirst, rLast)
			}
			out = append(out, fmt.Sprintf("      # ... (%s collapsed%s)", strings.Join(parts, ", "), loc))
		}
		unchanged, known, rFirst, rLast = 0, 0, 0, 0
	}
	mark := func(idx int) {
		if rFirst == 0 {
			rFirst = idx
		}
		rLast = idx
	}
	for i, ln := range lines {
		idx := i + 1
		if pyMatch(re.tfNoise, ln) != nil {
			if noise == 0 {
				nFirst = idx
			}
			nLast = idx
			noise++
			continue
		}
		if pySearch(re.tfDiag, ln) != nil || ptIsImportantLine(vis, gre, ln) {
			flush()
			out = append(out, ln)
			continue
		}
		st := pyStrip(ln)
		if pyMatch(re.tfSummary, st) != nil {
			flush()
			inRes = false
			if strings.HasPrefix(st, "Changes to Outputs:") {
				inOutputs = true
			}
			out = append(out, ln)
			continue
		}
		if inOutputs {
			out = append(out, ln)
			continue
		}
		if pyMatch(re.tfHdr, ln) != nil {
			flush()
			inRes, resIndent, kept = true, ptLeadingSpaces(ln), 0
			out = append(out, ln)
			continue
		}
		if pyMatch(re.tfBlock, ln) != nil {
			inRes, resIndent, kept = true, ptLeadingSpaces(ln), 0
			out = append(out, ln)
			continue
		}
		if inRes {
			indent := ptLeadingSpaces(ln)
			switch {
			case st == "}":
				flush()
				out = append(out, ln)
				if indent <= resIndent+2 {
					inRes = false
				}
			case strings.Contains(ln, "forces replacement") || strings.Contains(ln, "->"):
				flush()
				out = append(out, ln)
			case strings.Contains(ln, "(known after apply)"):
				mark(idx)
				known++
			case strings.HasPrefix(st, "+") || strings.HasPrefix(st, "-") || strings.HasPrefix(st, "~"):
				flush()
				out = append(out, ln)
			case strings.HasSuffix(st, "{") || st == "":
				flush()
				out = append(out, ln)
			case kept < 4:
				flush()
				out = append(out, ln)
				kept++
			default:
				mark(idx)
				unchanged++
			}
			continue
		}
		if st != "" {
			out = append(out, ln)
		}
	}
	flush()
	if noise > 0 {
		out = append([]string{fmt.Sprintf("[terraform plan: %d state-refresh/unchanged lines collapsed (lines %d-%d)]", noise, nFirst, nLast)}, out...)
	}
	result := strings.Join(out, "\n")
	if float64(pyStrLen(result)) < float64(pyStrLen(output))*0.85 {
		return result
	}
	return ""
}

// ptCompressMypy is compress_mypy ("" = None).
func ptCompressMypy(re *ptExtraRegexps, vis *ptVisRegexps, gre *ptGitRegexps, output string) string {
	lines := pySplitlines(output)
	if len(lines) < 15 {
		return ""
	}
	noteBody := func(ln string) (string, bool) {
		m := pyMatch(re.mypyNote, ln)
		if m == nil {
			return "", false
		}
		g, _, _, _ := pyreGroup(m, 1)
		return g, true
	}
	var out []string
	dropped := 0
	n := len(lines)
	for i := 0; i < n; {
		if body, ok := noteBody(lines[i]); ok {
			collapse := func(cont func(string, string) bool) bool {
				j := i + 1
				for j < n {
					bj, okj := noteBody(lines[j])
					if okj && cont(bj, lines[j]) {
						j++
					} else {
						break
					}
				}
				if j-i >= 4 {
					out = append(out, fmt.Sprintf("  ... (%d mypy overload variant notes collapsed, lines %d-%d)", j-i, i+1, j))
					dropped += j - i
					i = j
					return true
				}
				return false
			}
			if pyMatch(re.mypyOverloadHdr, body) != nil && collapse(func(b, ln string) bool {
				return (strings.HasPrefix(b, " ") || strings.HasPrefix(b, "\t")) && !ptIsImportantLine(vis, gre, ln)
			}) {
				continue
			}
			if pyMatch(re.mypyOverloadItem, body) != nil && collapse(func(b, ln string) bool {
				return pyMatch(re.mypyOverloadItem, b) != nil && !ptIsImportantLine(vis, gre, ln)
			}) {
				continue
			}
		}
		out = append(out, lines[i])
		i++
	}
	if dropped < 4 {
		return ""
	}
	result := strings.Join(out, "\n")
	if float64(pyStrLen(result)) < float64(pyStrLen(output))*0.85 {
		return result
	}
	return ""
}

// ptCompressNpmInstall is bash_compress._compress_npm_install; ok=false when
// its regexps are unavailable.
func ptCompressNpmInstall(output string) (string, bool) {
	br, vis, gre := ptBuildRegex(), ptVisRegex(), ptGitRegex()
	if br == nil || vis == nil || gre == nil {
		return "", false
	}
	if res := ptCompressPackageInstall(br, vis, gre, output); res != "" {
		return res, true
	}
	var kept []string
	for _, ln := range pySplitlines(pyStrip(output)) {
		if st := pyStrip(ln); st != "" && ptContainsAny(strings.ToLower(ln), "added", "removed", "audited", "packages",
			"vulnerabilit", "up to date", "successfully installed", "warn", "error", "fatal") {
			kept = append(kept, st)
		}
	}
	if len(kept) == 0 {
		return output, true
	}
	return strings.Join(kept, "\n"), true
}

// ptCompressForPattern is command_compress_extra.compress_for_pattern ("" =
// None); ok=false for a pattern it does not know.
func ptCompressForPattern(pattern, output, command string) (string, bool) {
	re, vis, gre, eg, br := ptExtraRegex(), ptVisRegex(), ptGitRegex(), ptEmitGateRegex(), ptBuildRegex()
	if re == nil || vis == nil || gre == nil || eg == nil || br == nil {
		return "", false
	}
	var res string
	switch pattern {
	case "git_ls":
		res = ptCompressGitLs(gre, output, command)
	case "gh_run_log":
		res = ptCompressGhRunLog(re, vis, gre, output)
	case "gh_list":
		res = ptCompressGhList(re, vis, gre, output)
	case "terraform_plan":
		res = ptCompressTerraformPlan(re, vis, gre, output)
	case "pkg_install":
		res = ptCompressPackageInstall(br, vis, gre, output)
	case "mypy":
		res = ptCompressMypy(re, vis, gre, output)
	default:
		return "", false
	}
	if res == "" {
		return "", true
	}
	feat := ptFeatureForCommand(command, output)
	if feat == "" {
		feat = pattern
	}
	return ptGateOrNone(eg, output, res, feat, "Bash", command, nil, false), true
}
