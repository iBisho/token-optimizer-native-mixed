package main

// pt_compress_misc.go: bash_compress slice 5d-3b, the lint, csv, k8s (with
// command_compress_extra.compress_kubectl_describe) and cloud_cli handlers
// of bash_compress.compress().

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

type ptMiscRegexps struct {
	lintCodes                          []*regexp2.Regexp
	lintFile, genericImportant, k8sEnv *regexp2.Regexp
}

var (
	ptMiscOnce sync.Once
	ptMiscRe   *ptMiscRegexps
)

func ptMiscRegex() *ptMiscRegexps {
	ptMiscOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptMiscRegexps{
			lintCodes: []*regexp2.Regexp{
				c(`\b([A-Z]{1,4}\d{2,5})\b`, 0),
				c(`\s([a-z][a-z0-9]*(?:-[a-z0-9]+)+)\s*$`, 0),
				c(`\b([A-Z][A-Za-z]+/[A-Z][A-Za-z]+)\b`, 0),
				c(`\(([a-z][a-z0-9]+)\)\s*$`, 0),
			},
			lintFile: c(`^(.*?):\d+(?::\d+)?[:\s]`, 0),
			genericImportant: c(`\b(error|errors|warn|warning|fail|failed|failure|exception|traceback|`+
				`fatal|panic|denied|refused|timeout|timed out)\b`, reI),
			k8sEnv: c(`(?:valueFrom|secretKeyRef|configMapKeyRef|<set to the key\b|`+
				`\b[A-Za-z0-9_]*_(?:URL|KEY|SECRET|TOKEN|PASSWORD|DSN)\b)`, reI),
		}
		if firstErr == nil {
			ptMiscRe = r
		}
	})
	return ptMiscRe
}

var ptLintBlocklist = []string{"CVE", "RFC", "ISO", "HTTP", "ISBN", "USD", "EUR", "GBP", "JPY", "SHA", "MD5", "PGP", "TCP", "UDP", "DNS"}

// ptCompressLint is bash_compress._compress_lint.
func ptCompressLint(re *ptMiscRegexps, output string) string {
	lines := pySplitlines(output)
	if len(lines) < 10 {
		return output
	}
	counts := map[string]int{}
	samples := map[string]string{}
	var summary []string
	total := 0
	files := map[string]bool{}
	for _, line := range lines {
		st := pyStrip(line)
		if st == "" {
			continue
		}
		code := ""
		for _, pat := range re.lintCodes {
			for _, m := range pyFindAll(pat, st) {
				g, _, _, _ := pyreGroup(m, 1)
				if ptHasPrefixAny(g, ptLintBlocklist) {
					continue
				}
				code = g
				break
			}
			if code != "" {
				break
			}
		}
		if code == "" {
			if ptContainsAny(strings.ToLower(st), "found", "error", "warning", "problem", "clean", "passed", "failed", "checked") {
				summary = append(summary, st)
			}
			continue
		}
		counts[code]++
		if fm := pyMatch(re.lintFile, st); fm != nil {
			g, _, _, _ := pyreGroup(fm, 1)
			if head := pyStrip(g); head != "" && ptContainsAny(head, "/", `\`, ".") {
				files[head] = true
			}
		}
		if _, ok := samples[code]; !ok {
			s := st
			if pyStrLen(s) > 140 {
				s = string([]rune(s)[:137]) + "..."
			}
			samples[code] = s
		}
		total++
	}
	if total < 5 {
		return output
	}
	codes := make([]string, 0, len(counts))
	for k := range counts {
		codes = append(codes, k)
	}
	sort.Slice(codes, func(a, b int) bool {
		if counts[codes[a]] != counts[codes[b]] {
			return counts[codes[a]] > counts[codes[b]]
		}
		return codes[a] < codes[b]
	})
	parts := []string{fmt.Sprintf("%d findings across %d rule codes", total, len(counts))}
	for _, c := range codes[:min(5, len(codes))] {
		parts = append(parts, fmt.Sprintf("  %s x%d: %s", c, counts[c], samples[c]))
	}
	if len(codes) > 5 {
		tail := 0
		for _, c := range codes[5:] {
			tail += counts[c]
		}
		parts = append(parts, fmt.Sprintf("  ... %d other codes (%d findings)", len(codes)-5, tail))
	}
	if len(files) > 0 {
		fl := make([]string, 0, len(files))
		for f := range files {
			fl = append(fl, f)
		}
		sort.Strings(fl)
		parts = append(parts, fmt.Sprintf("Files with findings (>= %d, parsed from finding lines, may under-count): %s", len(fl), strings.Join(fl, ", ")))
	}
	if len(summary) > 0 {
		parts = append(parts, "")
		parts = append(parts, summary[max(0, len(summary)-3):]...)
	}
	return strings.Join(parts, "\n")
}

// ptCompressCSV is bash_compress._compress_csv; ok=false when a quote
// character makes the csv module's parsing differ from a plain split.
func ptCompressCSV(output string) (string, bool) {
	lines := pySplitlines(pyStrip(output))
	if len(lines) < 20 {
		return output, true
	}
	delim := ","
	if strings.Contains(lines[0], "\t") {
		delim = "\t"
	}
	rows := make([][]string, 0, len(lines))
	for _, ln := range lines {
		if strings.Contains(ln, "\x00") {
			return output, true // _csv.Error: line contains NUL
		}
		if strings.Contains(ln, `"`) {
			return "", false
		}
		if ln == "" {
			rows = append(rows, nil)
			continue
		}
		fields := strings.Split(ln, delim)
		for _, f := range fields {
			if pyStrLen(f) > 131072 {
				return output, true // _csv.Error: field larger than field limit
			}
		}
		rows = append(rows, fields)
	}
	header := rows[0]
	if len(header) == 0 {
		return output, true
	}
	data := rows[1:]
	if len(data) < 19 {
		return output, true
	}
	preview := data[:min(15, len(data))]
	out := []string{strings.Join(header, delim)}
	for _, row := range preview {
		row = row[:min(40, len(row))]
		cells := make([]string, len(row))
		for i, c := range row {
			if pyStrLen(c) > 80 {
				c = string([]rune(c)[:80]) + "…"
			}
			cells[i] = c
		}
		out = append(out, strings.Join(cells, delim))
	}
	out = append(out, fmt.Sprintf("... (%d more rows, %d total)", len(data)-len(preview), len(data)))
	result := strings.Join(out, "\n")
	if pyStrLen(result) > 8192 {
		result = strings.Join([]string{out[0], out[1], out[len(out)-1]}, "\n")
	}
	return result, true
}

func ptLeadingSpaces(s string) int { return len(s) - len(strings.TrimLeft(s, " ")) }

var ptK8sCollapse = map[string]bool{"Annotations:": true, "Labels:": true, "Environment:": true, "Mounts:": true, "Volumes:": true,
	"Tolerations:": true, "Managed Fields:": true, "Args:": true, "Command:": true, "Data": true}

// ptCompressKubectlDescribe is command_compress_extra.compress_kubectl_describe ("" = None).
func ptCompressKubectlDescribe(re *ptMiscRegexps, vis *ptVisRegexps, gre *ptGitRegexps, output string) string {
	lines := pySplitlines(output)
	if len(lines) < 25 {
		return ""
	}
	if !strings.Contains(strings.Join(lines[:15], "\n"), "Name:") ||
		!ptContainsAny(output, "Namespace:", "Status:", "Events:", "Conditions:", "Containers:") {
		return ""
	}
	var out []string
	n := len(lines)
	for i := 0; i < n; {
		ln := lines[i]
		st := pyStrip(ln)
		indent := pyStrLen(ln) - pyStrLen(strings.TrimLeft(ln, " "))
		if indent == 0 && (st == "Events:" || st == "Conditions:") {
			out = append(out, ln)
			i++
			for i < n && (pyStrip(lines[i]) == "" || strings.HasPrefix(lines[i], " ")) {
				out = append(out, lines[i])
				i++
			}
			continue
		}
		key := st
		if k, _, found := strings.Cut(st, ":"); found {
			key = k + ":"
		}
		if ptK8sCollapse[key] && key != "Status:" {
			block := []string{ln}
			j := i + 1
			for j < n && pyStrip(lines[j]) != "" && ptLeadingSpaces(lines[j]) > indent {
				block = append(block, lines[j])
				j++
			}
			if len(block) > 6 {
				out = append(out, block[0])
				out = append(out, block[1:3]...)
				isEnv := key == "Environment:"
				var important []string
				for _, b := range block[3:] {
					if ptIsImportantLine(vis, gre, b) || (isEnv && pySearch(re.k8sEnv, b) != nil) {
						important = append(important, b)
					}
				}
				out = append(out, important...)
				if dropped := len(block) - 3 - len(important); dropped > 0 {
					out = append(out, fmt.Sprintf("%s... (%d more %s lines collapsed, lines %d-%d)",
						strings.Repeat(" ", indent+2), dropped, strings.TrimRight(key, ":"), i+4, j))
				}
				i = j
				continue
			}
		}
		out = append(out, ln)
		i++
	}
	result := strings.Join(out, "\n")
	if float64(pyStrLen(result)) < float64(pyStrLen(output))*0.85 {
		return result
	}
	return ""
}

// ptCompressK8s is bash_compress._compress_k8s.
func ptCompressK8s(re *ptMiscRegexps, vis *ptVisRegexps, gre *ptGitRegexps, output string) string {
	lines := pySplitlines(pyStrip(output))
	if len(lines) < 20 {
		return output
	}
	if strings.HasPrefix(lines[0], "NAME") || strings.HasPrefix(lines[0], "NAMESPACE") {
		data := lines[1:]
		total := len(data)
		if total < 19 {
			return output
		}
		out := append([]string{lines[0]}, data[:min(15, total)]...)
		rest := data[min(15, total):]
		var names []string
		for _, r := range rest {
			if f := pyFields(r); len(f) > 0 {
				names = append(names, f[0])
			}
		}
		if len(names) > 0 {
			out = append(out, fmt.Sprintf("... plus %d more rows (%d total; names only, a name not listed has no matching resource): %s",
				len(rest), total, strings.Join(names, ", ")))
		}
		return strings.Join(out, "\n")
	}
	if d := ptCompressKubectlDescribe(re, vis, gre, output); d != "" {
		return d
	}
	return ptCompressLogs(output)
}

// ptCompressCloudCLI is bash_compress._compress_cloud_cli.
func ptCompressCloudCLI(re *ptMiscRegexps, output string) string {
	lines := pySplitlines(pyStrip(output))
	if len(lines) < 25 {
		return output
	}
	var collapsed []string
	for i := 0; i < len(lines); {
		run := 1
		for i+run < len(lines) && lines[i+run] == lines[i] {
			run++
		}
		if run > 1 {
			collapsed = append(collapsed, fmt.Sprintf("%s  (x%d)", lines[i], run))
		} else {
			collapsed = append(collapsed, lines[i])
		}
		i += run
	}
	if len(collapsed) <= 25 {
		return strings.Join(collapsed, "\n")
	}
	middle := collapsed[15 : len(collapsed)-10]
	var important []string
	for _, ln := range middle {
		if pySearch(re.genericImportant, ln) != nil {
			important = append(important, ln)
		}
	}
	important = important[:min(75, len(important))]
	omitted := len(middle) - len(important)
	out := append([]string(nil), collapsed[:15]...)
	if len(important) > 0 {
		out = append(out, fmt.Sprintf("... %d lines omitted (kept %d error/warning lines) ...", omitted, len(important)))
		out = append(out, important...)
	} else {
		out = append(out, fmt.Sprintf("... %d lines omitted ...", omitted))
	}
	out = append(out, collapsed[len(collapsed)-10:]...)
	return strings.Join(out, "\n")
}
