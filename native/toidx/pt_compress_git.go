package main

// pt_compress_git.go: bash_compress slice 4b-2, bash_compress.compress() for
// the git patterns (git_status, git_log, git_log_basic, git_diff, git_ls) and
// their handlers. Any other pattern is "not sure" (the caller hands off).

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

type ptGitRegexps struct {
	commit, header, trailer, allHashes, outHash, ambiguous, emailTail, tz *regexp2.Regexp
	statLine, statSummary, lsTree, importantLine, ghFailRow               *regexp2.Regexp
}

var (
	ptGitOnce sync.Once
	ptGitRe   *ptGitRegexps
)

func ptGitRegex() *ptGitRegexps {
	ptGitOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptGitRegexps{
			commit:      c(`^commit ([0-9a-f]{40}|[0-9a-f]{64})(?: \((.*)\))?$`, 0),
			header:      c(`^(Author|Date|Merge|Commit|CommitDate|AuthorDate):\s*(.*)$`, 0),
			trailer:     c(`^(Signed-off-by|Co-authored-by|Reviewed-by|Acked-by|Tested-by|Reported-by|Suggested-by|Helped-by|Cc|Change-Id|Fixes|Closes|Refs?)\s*:`, reI),
			allHashes:   c(`(?m)^commit ([0-9a-f]{40}|[0-9a-f]{64})\b`, 0),
			outHash:     c(`(?m)^([0-9a-f]{10}) `, 0),
			ambiguous:   c("[\x00\r\x0b\x0c\x1c-\x1e\u0085  ]", 0),
			emailTail:   c(`\s*<[^>]*>\s*$`, 0),
			tz:          c(`[+-]\d{4}`, 0),
			statLine:    c(`^\s*(.+?)\s+\|\s+(?:(\d+)\s*[+-]*|(Bin\s+\d+\s*->\s*\d+\s*bytes))\s*$`, 0),
			statSummary: c(`^\s*\d+\s+files?\s+changed(?:,\s+\d+\s+insertions?\(\+\))?(?:,\s+\d+\s+deletions?\(-\))?\s*$`, 0),
			lsTree:      c(`^\d{6}\s+(?:blob|tree|commit)\s+[0-9a-f]{40,64}\t(.+)$`, 0),
			importantLine: c(`(?:##\[(?:error|warning)\]|`+
				`\b(?:error|errors|err!|fatal|panic|fail|failed|failure|exception|`+
				`traceback|assertionerror|warning|warn|deprecated|vulnerabilit|`+
				`conflict|incompatible|oomkilled|crashloopbackoff|imagepullbackoff|`+
				`evicted|unhealthy|backoff|denied|refused|timed out|timeout)\b|`+
				`exit code [1-9]|`+
				`^\s*File \".+\", line \d+)`, reI),
			ghFailRow: c(`^\s*[X✗✖]\s+`, 0),
		}
		if firstErr == nil {
			ptGitRe = r
		}
	})
	return ptGitRe
}

// ptCompressGitStatus is _compress_git_status.
func ptCompressGitStatus(output string) string {
	lines := pySplitlines(pyStrip(output))
	branch, ahead := "?", ""
	var staged, unstaged, untracked, unmerged []string
	section := ""
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "On branch "):
			branch = pyStrip(strings.ReplaceAll(line, "On branch ", ""))
		case strings.Contains(line, "ahead") || strings.Contains(line, "behind"):
			ahead = strings.TrimRight(strings.TrimLeft(pyStrip(line), "("), ")")
		case ptIn(pyStrip(line), "nothing to commit, working tree clean", "nothing to commit (working directory clean)",
			"nothing to commit, working directory clean"):
			if ahead != "" {
				return fmt.Sprintf("branch: %s, clean (%s)", branch, ahead)
			}
			return fmt.Sprintf("branch: %s, clean", branch)
		case strings.Contains(line, "Changes to be committed:"):
			section = "staged"
		case strings.Contains(line, "Changes not staged"):
			section = "unstaged"
		case strings.Contains(line, "Untracked files:"):
			section = "untracked"
		case strings.Contains(line, "Unmerged paths:"):
			section = "unmerged"
		case (strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "        ")) && section != "":
			fname := pyStrip(line)
			for _, p := range []string{"new file:", "modified:", "deleted:", "renamed:", "copied:", "both modified:",
				"both added:", "both deleted:", "added by us:", "added by them:", "deleted by us:", "deleted by them:"} {
				if strings.HasPrefix(fname, p) {
					fname = pyStrip(fname[len(p):])
					break
				}
			}
			switch section {
			case "staged":
				staged = append(staged, fname)
			case "unstaged":
				unstaged = append(unstaged, fname)
			case "untracked":
				untracked = append(untracked, fname)
			case "unmerged":
				unmerged = append(unmerged, fname)
			}
		}
	}
	if branch == "?" && ahead == "" && len(staged)+len(unstaged)+len(untracked)+len(unmerged) == 0 {
		return output
	}
	parts := []string{"branch: " + branch}
	if ahead != "" {
		parts = append(parts, ahead)
	}
	add := func(list []string, label string) {
		if len(list) > 0 {
			parts = append(parts, fmt.Sprintf("%d %s: %s", len(list), label, strings.Join(list, ", ")))
		}
	}
	add(staged, "staged")
	add(unstaged, "unstaged")
	add(untracked, "untracked")
	add(unmerged, "UNMERGED (merge conflicts)")
	if len(parts) > 2 {
		return strings.Join(parts, "\n")
	}
	return strings.Join(parts, ", ")
}

func ptPlural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

var ptWeekdays = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun",
	"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}
var ptMonths = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}
var ptMonthsLong = []string{"january", "february", "march", "april", "may", "june", "july", "august", "september",
	"october", "november", "december"}

func ptSmallInt(s string, lo, hi, maxDigits int) (int, bool) {
	if s == "" || len(s) > maxDigits {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, _ := strconv.Atoi(s)
	return n, n >= lo && n <= hi
}

// ptGitLogDate is _git_log_date: strptime(" ".join(parts[:5]),
// "%a %b %d %H:%M:%S %Y") in the C locale, raw.strip() on any failure.
func ptGitLogDate(re *ptGitRegexps, raw string) string {
	parts := strings.FieldsFunc(raw, isPySpace)
	fail := pyStrip(raw)
	if len(parts) < 5 {
		return fail
	}
	if !ptIn(strings.ToLower(parts[0]), ptWeekdays...) {
		return fail
	}
	mon := -1
	for i, m := range ptMonths {
		if strings.ToLower(parts[1]) == m || strings.ToLower(parts[1]) == ptMonthsLong[i] {
			mon = i + 1
		}
	}
	day, ok1 := ptSmallInt(parts[2], 1, 31, 2)
	hms := strings.Split(parts[3], ":")
	if mon < 0 || !ok1 || len(hms) != 3 {
		return fail
	}
	h, ok2 := ptSmallInt(hms[0], 0, 23, 2)
	mi, ok3 := ptSmallInt(hms[1], 0, 59, 2)
	sec, ok4 := ptSmallInt(hms[2], 0, 61, 2)
	year, ok5 := ptSmallInt(parts[4], 0, 9999, 4)
	if !ok2 || !ok3 || !ok4 || !ok5 || len(parts[4]) != 4 {
		return fail
	}
	if sec > 59 || year < 1 { // datetime() rejects what strptime parsed
		return fail
	}
	if day > ptDaysIn(year, mon) {
		return fail
	}
	tz := ""
	if len(parts) > 5 && pyFullmatch(re.tz, parts[5]) != nil {
		tz = parts[5]
	}
	out := fmt.Sprintf("%04d-%02d-%02d %02d:%02d", year, mon, day, h, mi)
	if tz != "" {
		out += " " + tz
	}
	return pyStrip(out)
}

func ptDaysIn(year, mon int) int {
	switch mon {
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	}
	return 31
}

type ptGitCommit struct {
	hash, deco string
	hasDeco    bool
	hdr        map[string]string
	msg        []string
	inMsg      bool
}

// ptCompressGitLog is _compress_git_log.
func ptCompressGitLog(re *ptGitRegexps, output string) string {
	if pySearch(re.ambiguous, output) != nil {
		return output
	}
	inputHashes := ptMatchStrs(re.allHashes, output, 1)
	if len(inputHashes) < 5 || len(inputHashes) > 50000 {
		return output
	}
	var commits []*ptGitCommit
	var cur *ptGitCommit
	stream := strings.Split(output, "\n")
	if len(stream) > 0 && stream[len(stream)-1] == "" {
		stream = stream[:len(stream)-1]
	}
	for _, line := range stream {
		if m := pyMatch(re.commit, line); m != nil {
			h, _, _, _ := pyreGroup(m, 1)
			d, _, _, ok := pyreGroup(m, 2)
			cur = &ptGitCommit{hash: h, deco: d, hasDeco: ok, hdr: map[string]string{}}
			commits = append(commits, cur)
			continue
		}
		if cur == nil {
			if !ptBlank(line) {
				return output
			}
			continue
		}
		if !cur.inMsg {
			if hm := pyMatch(re.header, line); hm != nil {
				k, _, _, _ := pyreGroup(hm, 1)
				v, _, _, _ := pyreGroup(hm, 2)
				cur.hdr[k] = v
				continue
			}
			if ptBlank(line) {
				cur.inMsg = true
				continue
			}
			return output
		}
		if !ptBlank(line) && !strings.HasPrefix(line, "    ") {
			return output
		}
		if strings.HasPrefix(line, "    ") {
			cur.msg = append(cur.msg, line[4:])
		} else {
			cur.msg = append(cur.msg, pyStrip(line))
		}
	}
	if len(commits) != len(inputHashes) {
		return output
	}
	for i, c := range commits {
		if c.hash != inputHashes[i] {
			return output
		}
	}
	hasDate := func(c *ptGitCommit) bool {
		_, d := c.hdr["Date"]
		_, ad := c.hdr["AuthorDate"]
		return d || ad
	}
	var truncated *ptGitCommit
	if last := commits[len(commits)-1]; !hasDate(last) || !last.inMsg {
		truncated = last
	}
	for _, c := range commits[:len(commits)-1] {
		if !hasDate(c) {
			return output
		}
	}
	var out []string
	for _, c := range commits {
		short := c.hash[:10]
		if c == truncated {
			out = append(out, short+" [truncated: the output ends inside this commit; its date, author and subject are not in the original stream]")
			continue
		}
		authorRaw, ok := c.hdr["Author"]
		if !ok {
			authorRaw = "?"
		}
		author := pyStrip(pySub(re.emailTail, authorRaw, func(*regexp2.Match) string { return "" }, 0))
		if author == "" {
			author = "?"
		}
		dateRaw := c.hdr["Date"]
		if dateRaw == "" {
			dateRaw = c.hdr["AuthorDate"]
		}
		date := ptGitLogDate(re, dateRaw)
		msg := append([]string(nil), c.msg...)
		for len(msg) > 0 && ptBlank(msg[0]) {
			msg = msg[1:]
		}
		var subj []string
		for len(msg) > 0 && !ptBlank(msg[0]) {
			subj = append(subj, pyStrip(msg[0]))
			msg = msg[1:]
		}
		subject := strings.Join(subj, " ")
		if subject == "" {
			subject = "(no message)"
		}
		var rest, trailers []string
		for _, m := range msg {
			if !ptBlank(m) {
				rest = append(rest, m)
				if pyMatch(re.trailer, pyStrip(m)) != nil {
					trailers = append(trailers, m)
				}
			}
		}
		body := len(rest) - len(trailers)
		var flags []string
		if _, ok := c.hdr["Merge"]; ok {
			flags = append(flags, "merge")
		}
		if body > 0 {
			flags = append(flags, "+"+ptPlural(body, "body line", "body lines"))
		}
		if len(trailers) > 0 {
			flags = append(flags, "+"+ptPlural(len(trailers), "trailer", "trailers"))
		}
		var coauth []string
		for _, t := range trailers {
			if strings.HasPrefix(strings.ToLower(pyStrip(t)), "co-authored-by") {
				_, after, _ := strings.Cut(t, ":")
				coauth = append(coauth, pyStrip(pySub(re.emailTail, after, func(*regexp2.Match) string { return "" }, 0)))
			}
		}
		if len(coauth) > 0 {
			flags = append(flags, "co-authors: "+strings.Join(coauth[:min(3, len(coauth))], ", "))
		}
		line := fmt.Sprintf("%s %s %s | %s", short, date, author, subject)
		if c.hasDeco && c.deco != "" {
			line += " (" + c.deco + ")"
		}
		if len(flags) > 0 {
			line += " [" + strings.Join(flags, "; ") + "]"
		}
		out = append(out, line)
	}
	bodyText := strings.Join(out, "\n")
	outHashes := ptMatchStrs(re.outHash, bodyText, 1)
	if len(outHashes) != len(inputHashes) {
		return output
	}
	for i, h := range inputHashes {
		if outHashes[i] != h[:10] {
			return output
		}
	}
	rawLines := pySplitlines(output)
	omitted := 0
	for _, ln := range rawLines {
		if st := pyStrip(ln); st != "" && !strings.Contains(bodyText, st) {
			omitted++
		}
	}
	note := ""
	if omitted > 0 {
		note = fmt.Sprintf(" (%d lines omitted in lines 1-%d)", omitted, len(rawLines))
	}
	header := fmt.Sprintf("[git log: %s, one line each: 10-char hash, date, author, subject. "+
		"Text in [ ] counts omitted body lines and trailers and names co-authors; "+
		"text in ( ) is branch/tag decoration. Author emails and message bodies are "+
		"omitted%s; the full original output is recoverable.]", ptPlural(len(commits), "commit", "commits"), note)
	return header + "\n" + bodyText
}

func ptIsImportantLine(vis *ptVisRegexps, re *ptGitRegexps, ln string) bool {
	return ptIsErrorOrFailureLine(vis, ln, false, true) || pySearch(re.importantLine, ln) != nil || pySearch(re.ghFailRow, ln) != nil
}

func ptSplitStatDirBase(p string) (string, string) {
	if strings.Contains(p, " => ") {
		if b := strings.Index(p, "{"); b > 0 {
			if s := strings.LastIndex(p[:b], "/"); s >= 0 {
				return p[:s+1], p[s+1:]
			}
		}
		return "./", p
	}
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i+1], p[i+1:]
	}
	return "./", p
}

// ptCompressGitDiffStat is command_compress_extra.compress_git_diff_stat ("" = None).
func ptCompressGitDiffStat(vis *ptVisRegexps, re *ptGitRegexps, output string) string {
	lines := pySplitlines(output)
	if len(lines) < 25 {
		return ""
	}
	for _, ln := range lines[:min(40, len(lines))] {
		if strings.HasPrefix(ln, "diff --git ") {
			return ""
		}
	}
	summary := -1
	for i := len(lines) - 1; i > max(-1, len(lines)-6); i-- {
		if pyMatch(re.statSummary, lines[i]) != nil {
			summary = i
			break
		}
	}
	if summary < 0 {
		return ""
	}
	type entry struct {
		path, bin string
		count     int
	}
	var pre, extra []ptNumLine
	var entries []entry
	for i, ln := range lines[:summary] {
		lno := i + 1
		if m := pyMatch(re.statLine, ln); m != nil {
			p, _, _, _ := pyreGroup(m, 1)
			cnt := 0
			if g, _, _, ok := pyreGroup(m, 2); ok && g != "" {
				cnt, _ = strconv.Atoi(g)
			}
			bin, _, _, _ := pyreGroup(m, 3)
			entries = append(entries, entry{pyStrip(p), bin, cnt})
		} else if len(entries) == 0 {
			pre = append(pre, ptNumLine{lno, ln})
		} else if !ptBlank(ln) {
			extra = append(extra, ptNumLine{lno, ln})
		}
	}
	if len(entries) < 20 {
		return ""
	}
	groups := map[string][]string{}
	var dirs []string
	for _, e := range entries {
		d, base := ptSplitStatDirBase(e.path)
		if _, seen := groups[d]; !seen {
			dirs = append(dirs, d)
		}
		r := fmt.Sprintf("%s(%d)", base, e.count)
		if e.bin != "" {
			r = fmt.Sprintf("%s(%s)", base, e.bin)
		}
		groups[d] = append(groups[d], r)
	}
	var out []string
	if len(pre) > 0 {
		for _, p := range pre[:min(10, len(pre))] {
			out = append(out, p.line)
		}
		if len(pre) > 10 {
			var omitted []int
			for _, p := range pre[10:] {
				if ptIsImportantLine(vis, re, p.line) {
					out = append(out, p.line)
				} else if !ptBlank(p.line) {
					omitted = append(omitted, p.n)
				}
			}
			if len(omitted) > 0 {
				out = append(out, fmt.Sprintf("... %d preamble lines omitted (lines %d-%d) ...", len(omitted), omitted[0], omitted[len(omitted)-1]))
			}
		}
	}
	out = append(out, fmt.Sprintf("[git diff --stat: %d files, grouped by dir]", len(entries)))
	ptSortStrings(dirs)
	for _, d := range dirs {
		out = append(out, "  "+d+" "+strings.Join(groups[d], ", "))
	}
	if len(extra) > 0 {
		for _, e := range extra[:min(10, len(extra))] {
			out = append(out, e.line)
		}
		if len(extra) > 10 {
			var omitted []int
			for _, e := range extra[10:] {
				if ptIsImportantLine(vis, re, e.line) {
					out = append(out, e.line)
				} else {
					omitted = append(omitted, e.n)
				}
			}
			if len(omitted) > 0 {
				out = append(out, fmt.Sprintf("... %d extra lines omitted (lines %d-%d) ...", len(omitted), omitted[0], omitted[len(omitted)-1]))
			}
		}
	}
	out = append(out, lines[summary:]...)
	result := strings.Join(out, "\n")
	if float64(pyStrLen(result)) < float64(pyStrLen(output))*0.75 {
		return result
	}
	return ""
}

// ptSortStrings sorts like Python's sorted() on str (code point order).
func ptSortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// ptCompressGitDiff is _compress_git_diff.
func ptCompressGitDiff(vis *ptVisRegexps, re *ptGitRegexps, output string) string {
	if stat := ptCompressGitDiffStat(vis, re, output); stat != "" {
		return stat
	}
	lines := pySplitlines(pyStrip(output))
	if len(lines) <= 50 {
		return output
	}
	add, del := 0, 0
	var changed []string
	for _, ln := range lines {
		if strings.HasPrefix(ln, "+") && !strings.HasPrefix(ln, "+++") {
			add++
		}
		if strings.HasPrefix(ln, "-") && !strings.HasPrefix(ln, "---") {
			del++
		}
		if strings.HasPrefix(ln, "diff --git ") {
			changed = append(changed, ln)
		}
	}
	res := append([]string(nil), lines[:30]...)
	res = append(res, fmt.Sprintf("\n... (%d more lines, lines 31-%d, +%d/-%d total)", len(lines)-30, len(lines), add, del))
	if len(changed) > 0 {
		var names []string
		for _, c := range changed {
			parts := strings.Split(c, " b/")
			names = append(names, parts[len(parts)-1])
		}
		res = append(res, fmt.Sprintf("All %d changed files: ", len(names))+strings.Join(names, ", "))
	}
	return strings.Join(res, "\n")
}

// ptCompressGitLs is command_compress_extra.compress_git_ls ("" = None).
func ptCompressGitLs(re *ptGitRegexps, output, command string) string {
	var lines []string
	for _, ln := range pySplitlines(output) {
		if !ptBlank(ln) {
			lines = append(lines, ln)
		}
	}
	if len(lines) < 25 || len(lines) > 50_000 {
		return ""
	}
	var paths []string
	isTree := false
	for _, ln := range lines {
		if m := pyMatch(re.lsTree, ln); m != nil {
			isTree = true
			g, _, _, _ := pyreGroup(m, 1)
			paths = append(paths, g)
			continue
		}
		if ptHasPrefixAny(ln, []string{"fatal:", "error:", "usage:"}) {
			return ""
		}
		paths = append(paths, ln)
	}
	groups := map[string][]string{}
	var dirs, root []string
	for _, p := range paths {
		if i := strings.LastIndex(p, "/"); i >= 0 {
			d := p[:i+1]
			if _, seen := groups[d]; !seen {
				dirs = append(dirs, d)
			}
			groups[d] = append(groups[d], p[i+1:])
		} else {
			root = append(root, p)
		}
	}
	label := "git ls-files"
	if isTree || strings.Contains(command, "ls-tree") {
		label = "git ls-tree"
	}
	out := []string{fmt.Sprintf("[%s: %d paths total, grouped by directory]", label, len(paths))}
	if len(root) > 0 {
		out = append(out, "./ "+strings.Join(root, " "))
	}
	ptSortStrings(dirs)
	for _, d := range dirs {
		out = append(out, d+" "+strings.Join(groups[d], " "))
	}
	result := strings.Join(out, "\n")
	if float64(pyStrLen(result)) < float64(pyStrLen(output))*0.75 {
		return result
	}
	return ""
}

// ptFeatureForCommand is command_compress_extra.feature_for_command ("" = None).
func ptFeatureForCommand(command, output string) string {
	toks, err := ptShlexSplit(command)
	if err != nil {
		return ""
	}
	features := map[string]string{"git_diff_stat": "cmd_git_diff_stat", "git_ls": "cmd_git_ls", "gh_run_log": "cmd_gh_log",
		"gh_list": "cmd_gh_list", "terraform_plan": "cmd_terraform", "kubectl_describe": "cmd_kubectl_describe",
		"pkg_install": "cmd_pkg_install", "mypy": "cmd_mypy"}
	if f, ok := features[ptExtraDetect(toks)]; ok {
		return f
	}
	tokens := ptExtractPrimaryTokens(toks)
	if len(tokens) == 0 {
		return ""
	}
	cmd := ptBase(tokens[0])
	sub := ""
	if len(tokens) > 1 {
		sub = tokens[1]
	}
	if cmd == "git" {
		j := 1
		for j < len(tokens) && strings.HasPrefix(tokens[j], "-") {
			if ptIn(tokens[j], "-C", "-c", "--git-dir", "--work-tree") {
				j += 2
			} else {
				j++
			}
		}
		gsub := ""
		if j < len(tokens) {
			gsub = tokens[j]
		}
		if gsub == "diff" || gsub == "show" {
			stat := false
			for _, t := range tokens[min(j+1, len(tokens)):] {
				if t == "--stat" || strings.HasPrefix(t, "--stat=") {
					stat = true
				}
			}
			if stat {
				patch := false
				if output != "" {
					ls := pySplitlines(output)
					for _, ln := range ls[:min(40, len(ls))] {
						if strings.HasPrefix(ln, "diff --git ") {
							patch = true
						}
					}
				}
				if !patch {
					return "cmd_git_diff_stat"
				}
			}
		}
	}
	if cmd == "kubectl" && sub == "describe" {
		return "cmd_kubectl_describe"
	}
	if cmd == "npm" && ptIn(sub, "install", "ci") {
		return "cmd_pkg_install"
	}
	return ""
}

// ptNativeCompressPatterns: the _detect_pattern results whose handler is
// ported (git, then the test runners).
var ptNativeCompressPatterns = map[string]bool{"git_status": true, "git_log": true, "git_log_basic": true, "git_diff": true,
	"git_ls": true, "pytest": true, "jest": true, "build": true, "search_results": true,
	"ls": true, "list": true, "tree": true, "logs": true, "progress": true, "disk_stats": true, "sqlite3": true,
	"find": true, "find_raw": true, "lint": true, "csv": true, "k8s": true, "cloud_cli": true, "json": true,
	"docker_output": true, "gh_run_log": true, "gh_list": true, "terraform_plan": true, "pkg_install": true, "mypy": true, "npm_install": true}

// ptCompressBash is bash_compress.compress(command, raw, returncode,
// stderr) for the ported patterns; ok=false for any other pattern or text
// this port cannot judge (the caller hands off).
func ptCompressBash(command, raw string, exitCode *int64, exitNonZero bool, stderr string) (string, bool) {
	vis, gre, eg, rre := ptVisRegex(), ptGitRegex(), ptEmitGateRegex(), ptRunnerRegex()
	if vis == nil || gre == nil || eg == nil || rre == nil || !ptCoreRegex() || !ptErrGateRegex() {
		return "", false
	}
	if unsafe, ok := ptUnsafeCompoundOutput(command); !ok {
		return "", false
	} else if unsafe {
		return raw, true
	}
	if ptLooksLikeFailureBC(exitCode, exitNonZero, stderr) {
		return raw, true
	}
	if raw == "" || pyStrLen(raw) < 100 {
		return raw, true
	}
	cleaned := ptStripANSI(raw)
	if pyCaseRisky(cleaned) || pyUnicodeRisky(cleaned) {
		return "", false
	}
	pattern, ok := ptDetectPattern(command)
	if !ok || (pattern != "" && !ptNativeCompressPatterns[pattern]) {
		return "", false
	}
	sre := ptSearchRegex()
	if sre == nil {
		return "", false
	}
	fre, mre := ptFindRegex(), ptMiscRegex()
	if fre == nil || mre == nil {
		return "", false
	}
	summarizer := pattern == "git_log" || pattern == "find"
	isSearch := pattern == "search_results"
	preserved := ptFindPreservedLines(cleaned, isSearch)
	if !summarizer {
		preserved = ptMergeSets(preserved, ptFindDistinctiveLines(cleaned))
	}
	priority := ptFindPriorityLines(vis, cleaned, ptErrorAndForeignPatterns(), isSearch)
	preserved = ptMergeSets(preserved, priority)
	if pattern == "" && ptLooksLikeStackTrace(sre, cleaned) {
		pattern = "stack_trace"
	}
	var compressed string
	switch pattern {
	case "":
		if pyStrLen(cleaned) < 2000 {
			return cleaned, true
		}
		compressed = ptCompressGenericExact(vis, cleaned, 20, 20)
	case "stack_trace":
		compressed = ptCompressStackTrace(sre, cleaned)
	case "find":
		c, ok := ptCompressFind(fre, gre, cleaned, command)
		if !ok {
			return "", false
		}
		compressed = c
	case "find_raw":
		compressed = cleaned
	case "lint":
		compressed = ptCompressLint(mre, cleaned)
	case "csv":
		c, ok := ptCompressCSV(cleaned)
		if !ok {
			return "", false
		}
		compressed = c
	case "k8s":
		compressed = ptCompressK8s(mre, vis, gre, cleaned)
	case "cloud_cli":
		compressed = ptCompressCloudCLI(mre, cleaned)
	case "json", "docker_output":
		f := ptCompressJSON
		if pattern == "docker_output" {
			f = ptCompressDockerOutput
		}
		c, ok := f(cleaned)
		if !ok {
			return "", false
		}
		compressed = c
	case "ls":
		compressed = ptCompressLs(cleaned)
	case "list":
		compressed = ptCompressList(cleaned)
	case "tree":
		compressed = ptCompressTree(cleaned)
	case "logs":
		compressed = ptCompressLogs(cleaned)
	case "progress":
		c, ok := ptCompressProgress(cleaned)
		if !ok {
			return "", false
		}
		compressed = c
	case "disk_stats":
		compressed = ptCompressDiskStats(cleaned)
	case "sqlite3":
		compressed = ptCompressSqlite3(cleaned)
	case "search_results":
		c, ok := ptCompressSearchResults(sre, vis, cleaned, command)
		if !ok {
			return "", false
		}
		compressed = c
	case "git_status":
		compressed = ptCompressGitStatus(cleaned)
	case "git_log":
		compressed = ptCompressGitLog(gre, cleaned)
	case "git_log_basic":
		compressed = cleaned
	case "git_diff":
		compressed = ptCompressGitDiff(vis, gre, cleaned)
	case "pytest":
		compressed = ptCompressPytest(rre, cleaned, command)
	case "jest":
		compressed = ptCompressJest(cleaned)
	case "build":
		c, ok := ptCompressBuildPattern(cleaned)
		if !ok {
			return "", false
		}
		compressed = c
	case "npm_install":
		c, ok := ptCompressNpmInstall(cleaned)
		if !ok {
			return "", false
		}
		compressed = c
	case "git_ls", "gh_run_log", "gh_list", "terraform_plan", "pkg_install", "mypy":
		// No handler in _PATTERN_HANDLERS: compress_for_pattern, else cleaned.
		res, ok := ptCompressForPattern(pattern, cleaned, command)
		if !ok {
			return "", false
		}
		compressed = cleaned
		if res != "" {
			compressed = res
		}
	}
	if len(preserved) > 0 {
		compressed = ptReinject(compressed, cleaned, preserved, priority, summarizer)
	}
	stmts, okSplit := ptSplitStatements(command)
	if okSplit && len(stmts) > 0 {
		boundary, ok := ptEchoBoundary(stmts)
		if !ok {
			return "", false
		}
		if boundary != "" && !(ptIn(boundary, pySplitlines(cleaned)...) && ptIn(boundary, pySplitlines(compressed)...)) {
			return raw, true
		}
	}
	orig := ptEstimateTokens(cleaned)
	comp := ptEstimateTokens(compressed)
	if orig > 0 && 1.0-float64(comp)/float64(orig) < 0.10 {
		return cleaned, true
	}
	feat := "bash_search_noise_fold"
	if !isSearch || !strings.Contains(compressed, "[Folded noisy matches:") {
		if feat = ptFeatureForCommand(command, cleaned); feat == "" {
			feat = "bash_compress_pipeline"
		}
	}
	compressed = ptEnforceVisibility(vis, cleaned, compressed, isSearch, pattern == "git_log" || pattern == "find" || ptIn(feat, "cmd_git_diff_stat", "cmd_git_ls"))
	return ptGateOrRaw(eg, cleaned, compressed, feat, "Bash", command, exitCode, false), true
}
