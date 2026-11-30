package main

// pt_compress_lists.go: bash_compress slice 5d-2, the listing and log
// handlers of bash_compress.compress(): ls, list, tree, logs, progress,
// disk_stats and sqlite3.

import (
	"fmt"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

func pyFields(s string) []string { return strings.FieldsFunc(s, isPySpace) }

// pySplitWSMax is str.split(None, maxsplit): leading whitespace dropped,
// the remainder after maxsplit splits kept with its trailing whitespace.
func pySplitWSMax(s string, maxsplit int) []string {
	var out []string
	rs := []rune(s)
	i, n := 0, len(rs)
	for len(out) < maxsplit {
		for i < n && isPySpace(rs[i]) {
			i++
		}
		if i >= n {
			return out
		}
		j := i
		for j < n && !isPySpace(rs[j]) {
			j++
		}
		out = append(out, string(rs[i:j]))
		i = j
	}
	for i < n && isPySpace(rs[i]) {
		i++
	}
	if i < n {
		out = append(out, string(rs[i:]))
	}
	return out
}

// ptLsEntryName is bash_compress._ls_entry_name.
func ptLsEntryName(line string) string {
	toks := pyFields(line)
	if len(toks) == 0 {
		return line
	}
	first := []rune(toks[0])
	long := len(toks) >= 9 && (len(first) == 10 || len(first) == 11) && strings.ContainsRune("bcdlps-", first[0])
	if long {
		for _, r := range first[1:10] {
			if !strings.ContainsRune("rwxXsStT-", r) {
				long = false
				break
			}
		}
	}
	if long {
		parts := pySplitWSMax(line, 8)
		name := parts[len(parts)-1]
		name, _, _ = strings.Cut(name, " -> ")
		return pyRstrip(name)
	}
	return pyRstrip(line)
}

func pyRstrip(s string) string {
	return strings.TrimRightFunc(s, isPySpace)
}

// ptCompressLs is bash_compress._compress_ls.
func ptCompressLs(output string) string {
	lines := pySplitlines(pyStrip(output))
	if len(lines) <= 50 {
		return output
	}
	rest := lines[50:]
	names := make([]string, 0, len(rest))
	for _, ln := range rest {
		names = append(names, ptLsEntryName(ln))
	}
	out := append(append([]string(nil), lines[:50]...),
		fmt.Sprintf("... plus %d more (names only, none dropped): %s", len(rest), strings.Join(names, ", ")))
	return strings.Join(out, "\n")
}

// ptCompressList is bash_compress._compress_list.
func ptCompressList(output string) string {
	lines := pySplitlines(output)
	nonEmpty := 0
	for _, ln := range lines {
		if pyStrip(ln) != "" {
			nonEmpty++
		}
	}
	if nonEmpty < 20 {
		return output
	}
	var header, data []string
	seen := false
	for _, line := range lines {
		st := pyStrip(line)
		if st == "" {
			continue
		}
		if !seen && (strings.Trim(st, "-= ") == "" ||
			ptHasPrefixAny(strings.ToLower(st), []string{"package", "name ", "container", "image", "repository"})) {
			header = append(header, line)
			continue
		}
		seen = true
		data = append(data, line)
	}
	if len(data) < 20 {
		return output
	}
	out := append(append([]string(nil), header...), data[:10]...)
	rest := data[10:]
	blob := strings.ToUpper(strings.Join(header, " "))
	docker := strings.Contains(blob, "CONTAINER ID") && strings.Contains(blob, "NAMES")
	nameOf := func(ln string) string {
		toks := pyFields(ln)
		if len(toks) == 0 {
			return ""
		}
		if ptContainsAny(ln, "+--", "|--", "`--", `\--`, "├", "└", "│", "|__") {
			c := ln
			for _, g := range []string{"+--", "|--", "`--", `\--`, "├──", "└──", "│", "|__"} {
				c = strings.ReplaceAll(c, g, " ")
			}
			if ct := pyFields(c); len(ct) > 0 {
				return ct[0]
			}
			return ""
		}
		if docker {
			return toks[len(toks)-1]
		}
		return toks[0]
	}
	var names []string
	for _, ln := range rest {
		if n := nameOf(ln); n != "" {
			names = append(names, n)
		}
	}
	out = append(out, fmt.Sprintf("... plus %d more entries (names only; a name not listed is not present): %s",
		len(rest), strings.Join(names, ", ")))
	return strings.Join(out, "\n")
}

var (
	ptProgressOnce               sync.Once
	ptDockerProgRe, ptPullProgRe *regexp2.Regexp
	ptProgressNoisy              = []string{"Downloading ", "Collecting ", "Resolving ", "Building wheels ", "Created wheel", "Using cached ", "Requirement already ", "Extracting", "Transferring"}
	ptProgressKeep               = []string{"error", "warning", "fail", "fatal", "successfully", "built ", "installed", "complete", "naming to", "exporting"}
)

// ptCompressProgress is bash_compress._compress_progress; ok=false when
// its regexps are unavailable.
func ptCompressProgress(output string) (string, bool) {
	ptProgressOnce.Do(func() {
		ptDockerProgRe, _ = pyCompile(`^#\d+\s+`, 0)
		ptPullProgRe, _ = pyCompile(`^[a-f0-9]{12}:\s+(Pulling|Waiting|Already|Extracting|Download|Verifying)`, 0)
	})
	if ptDockerProgRe == nil || ptPullProgRe == nil {
		return "", false
	}
	lines := pySplitlines(output)
	if len(lines) < 20 {
		return output, true
	}
	var keep []string
	dropped := 0
	for _, raw := range lines {
		st := pyStrip(raw)
		if st == "" {
			continue
		}
		if ptContainsAny(strings.ToLower(st), ptProgressKeep...) {
			keep = append(keep, st)
			continue
		}
		if ptHasPrefixAny(st, ptProgressNoisy) ||
			(pyMatch(ptDockerProgRe, st) != nil && !strings.Contains(st, "DONE")) ||
			pyMatch(ptPullProgRe, st) != nil {
			dropped++
			continue
		}
		keep = append(keep, st)
	}
	if dropped < max(10, len(lines)/4) {
		return output, true
	}
	return strings.Join(keep, "\n"), true
}

// ptTreeLineDepth is bash_compress._tree_line_depth.
func ptTreeLineDepth(line string) int {
	rs := []rune(line)
	depth := 0
	for i := 0; i+4 <= len(rs); i += 4 {
		switch string(rs[i : i+4]) {
		case "│   ", "    ":
			depth++
		case "├── ", "└── ":
			return depth + 1
		default:
			return depth
		}
	}
	return depth
}

// ptCompressTree is bash_compress._compress_tree.
func ptCompressTree(output string) string {
	lines := pySplitlines(output)
	if len(lines) < 20 {
		return output
	}
	var out []string
	truncated := 0
	for _, line := range lines {
		if pyStrip(line) == "" || ptTreeLineDepth(line) <= 2 {
			out = append(out, line)
		} else {
			truncated++
		}
	}
	if truncated == 0 {
		return output
	}
	out = append(out, fmt.Sprintf("... (%d entries at depth > 2 truncated)", truncated))
	return strings.Join(out, "\n")
}

// ptCompressLogs is bash_compress._compress_logs.
func ptCompressLogs(output string) string {
	lines := pySplitlines(output)
	if len(lines) < 20 {
		return output
	}
	var out []string
	removed := 0
	for i := 0; i < len(lines); {
		run := 1
		for i+run < len(lines) && lines[i+run] == lines[i] {
			run++
		}
		if run > 1 {
			out = append(out, fmt.Sprintf("%s  (x%d)", lines[i], run))
			removed += run - 1
		} else {
			out = append(out, lines[i])
		}
		i += run
	}
	if removed < max(10, len(lines)/3) {
		return output
	}
	return strings.Join(out, "\n")
}

// ptCompressSqlite3 is bash_compress._compress_sqlite3.
func ptCompressSqlite3(output string) string {
	lines := pySplitlines(pyStrip(output))
	if len(lines) < 30 {
		return output
	}
	out := append(append([]string(nil), lines[:2]...), lines[2:22]...)
	out = append(out, fmt.Sprintf("... (%d more rows, %d total)", len(lines)-22, len(lines)))
	return strings.Join(out, "\n")
}

// ptCompressDiskStats is bash_compress._compress_disk_stats.
func ptCompressDiskStats(output string) string {
	lines := pySplitlines(pyStrip(output))
	if len(lines) < 20 {
		return output
	}
	out := append([]string(nil), lines[:3]...)
	out = append(out, fmt.Sprintf("... (%d entries omitted, lines %d-%d)", len(lines)-8, 4, len(lines)-5))
	out = append(out, lines[len(lines)-5:]...)
	return strings.Join(out, "\n")
}
