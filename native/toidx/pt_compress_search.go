package main

// pt_compress_search.go: bash_compress slice 5d-1, the search and generic
// paths of bash_compress.compress(): "search_results" (_compress_search_results
// with bash_search_results.render_search_results), unmatched commands
// (_compress_generic via visibility_rule.compress_generic_exact) and the
// stack-trace detection that runs before it (_compress_stack_trace).

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

type ptSearchRegexps struct {
	fileLine, searchMatch, minified, tokSplit *regexp2.Regexp
	stackMarkers, stackFrame                  *regexp2.Regexp
}

var (
	ptSearchOnce sync.Once
	ptSearchRe   *ptSearchRegexps
)

func ptSearchRegex() *ptSearchRegexps {
	ptSearchOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptSearchRegexps{
			fileLine:    c(`^(.+?):(\d+)[:](.*)$`, 0),
			searchMatch: c(`^((?:[A-Za-z]:)?[^:\n]+):(\d+):(.*)$`, 0),
			minified:    c(`(?:\.min\.(?:m|c)?js|\.min\.css)$`, reI),
			tokSplit:    c(`[/=:,]`, 0),
			stackMarkers: c(`(?:Traceback \(most recent call last\)|`+
				`^\s+at\s+[\w.$]+\(|`+
				`Caused by:|`+
				`Exception in thread|`+
				`^\s+at\s+[\w.]+\([^)]+:\d+\))`, reM),
			stackFrame: c(`^\s+(?:at\s+)?(.+?)\s+`, 0),
		}
		if firstErr == nil {
			ptSearchRe = r
		}
	})
	return ptSearchRe
}

var ptNoisyFolders = []string{"node_modules", "dist", "build", ".git", "vendor"}

var ptLockfileNames = map[string]bool{}

func init() {
	for _, n := range strings.Fields("package-lock.json yarn.lock pnpm-lock.yaml cargo.lock poetry.lock gemfile.lock " +
		"composer.lock go.sum podfile.lock pipfile.lock uv.lock bun.lock bun.lockb shrinkwrap.json npm-shrinkwrap.json " +
		"flake.lock mix.lock pubspec.lock") {
		ptLockfileNames[n] = true
	}
}

// ptExplicitlyTargeted is bash_search_results._explicitly_targeted.
func ptExplicitlyTargeted(re *ptSearchRegexps, command string) (map[string]bool, bool, bool) {
	folders := map[string]bool{}
	locks, minified := false, false
	var toks []string
	if command != "" {
		t, err := ptShlexSplit(command)
		if err != nil {
			t = strings.FieldsFunc(command, isPySpace)
		}
		toks = t
	}
	if len(toks) > 1 {
		for _, tok := range toks[1:] {
			low := strings.ReplaceAll(strings.ToLower(tok), `\`, "/")
			var parts []string
			for _, p := range pySplit(re.tokSplit, low) {
				if p != "" {
					parts = append(parts, p)
				}
			}
			for _, f := range ptNoisyFolders {
				if ptIn(f, parts...) || strings.Contains(low, "/"+f) || strings.HasPrefix(low, f+"/") {
					folders[f] = true
				}
			}
			for n := range ptLockfileNames {
				if strings.Contains(low, n) {
					locks = true
				}
			}
			if strings.Contains(low, ".lock") || strings.Contains(low, "lockfile") {
				locks = true
			}
			if ptContainsAny(low, ".min.js", ".min.mjs", ".min.cjs", ".min.css", "min.js", "minified") {
				minified = true
			}
		}
	}
	return folders, locks, minified
}

// ptClassifyNoisyPath is bash_search_results.classify_noisy_path ("" = None).
func ptClassifyNoisyPath(re *ptSearchRegexps, fp string, folders map[string]bool, locks, minified bool) string {
	norm := strings.ReplaceAll(fp, `\`, "/")
	norm = strings.TrimPrefix(norm, "./")
	var parts []string
	for _, p := range strings.Split(norm, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	for idx, seg := range parts[:len(parts)-1] {
		if ptIn(seg, ptNoisyFolders...) {
			if folders[seg] {
				return ""
			}
			return strings.Join(parts[:idx+1], "/") + "/"
		}
	}
	baseLow := strings.ToLower(parts[len(parts)-1])
	parent := "./"
	if len(parts) > 1 {
		parent = strings.Join(parts[:len(parts)-1], "/") + "/"
	}
	if ptLockfileNames[baseLow] {
		if locks {
			return ""
		}
		return parent + " (lockfiles)"
	}
	if pySearch(re.minified, baseLow) != nil {
		if minified {
			return ""
		}
		return parent + " (*.min.js)"
	}
	return ""
}

type ptSearchFile struct {
	name  string
	lines []string
}

type ptFoldBucket struct {
	label        string
	files, count int
	locks        []string
}

// ptLineRangeSuffix is bash_search_results._line_range_suffix; ok=false
// when a line number does not fit an int64 or is not ASCII.
func ptLineRangeSuffix(re *ptSearchRegexps, lines []string) (string, bool) {
	var nums []int
	for _, ln := range lines {
		m := pyMatch(re.searchMatch, ln)
		if m == nil {
			continue
		}
		g, _, _, _ := pyreGroup(m, 2)
		n, err := strconv.Atoi(g)
		if err != nil {
			return "", false
		}
		nums = append(nums, n)
	}
	return ptFormatLineRange(nums), true
}

// ptRenderSearchResults is bash_search_results.render_search_results.
func ptRenderSearchResults(re *ptSearchRegexps, vis *ptVisRegexps, files []ptSearchFile, noFile []string, command string) (string, bool) {
	const maxPer, maxFiles = 3, 20
	folders, locks, minified := ptExplicitlyTargeted(re, command)
	var kept []ptSearchFile
	var folded []*ptFoldBucket
	byLabel := map[string]*ptFoldBucket{}
	for _, f := range files {
		bucket := ptClassifyNoisyPath(re, f.name, folders, locks, minified)
		if bucket == "" {
			kept = append(kept, f)
			continue
		}
		e := byLabel[bucket]
		if e == nil {
			e = &ptFoldBucket{label: bucket}
			byLabel[bucket] = e
			folded = append(folded, e)
		}
		e.files++
		e.count += len(f.lines)
		if strings.HasSuffix(bucket, "(lockfiles)") {
			b := strings.ReplaceAll(f.name, `\`, "/")
			if i := strings.LastIndex(b, "/"); i >= 0 {
				b = b[i+1:]
			}
			if !ptIn(b, e.locks...) {
				e.locks = append(e.locks, b)
			}
		}
	}
	var result []string
	count := 0
	for _, f := range kept {
		if count >= maxFiles {
			break
		}
		if len(f.lines) <= maxPer {
			result = append(result, f.lines...)
		} else {
			result = append(result, f.lines[:maxPer]...)
			hidden := f.lines[maxPer:]
			loc, ok := ptLineRangeSuffix(re, hidden)
			if !ok {
				return "", false
			}
			note := "(content omitted)"
			if loc != "" {
				note = "(" + loc + ")"
			}
			result = append(result, fmt.Sprintf("  ... %d more matches in %s %s ...", len(hidden), f.name, note))
		}
		count++
	}
	if count < len(kept) {
		result = append(result, fmt.Sprintf("... plus %d more files with matches (filenames + counts, content omitted):", len(kept)-count))
		for _, f := range kept[count:] {
			loc, ok := ptLineRangeSuffix(re, f.lines)
			if !ok {
				return "", false
			}
			suffix := ""
			if loc != "" {
				suffix = " (" + loc + ")"
			}
			result = append(result, fmt.Sprintf("  %s: %d matches%s", f.name, len(f.lines), suffix))
		}
	}
	if len(folded) > 0 {
		tm, tf := 0, 0
		for _, b := range folded {
			tm += b.count
			tf += b.files
		}
		if len(result) > 0 {
			result = append(result, "")
		}
		result = append(result, fmt.Sprintf("[Folded noisy matches: %d matches collapsed across %d files in %d folder(s) (not explicitly targeted):]",
			tm, tf, len(folded)))
		for _, b := range folded {
			label := b.label
			if len(b.locks) > 0 {
				label = b.label[:len(b.label)-1] + ": " + strings.Join(b.locks, ", ") + ")"
			}
			fw, mw := "files", "matches"
			if b.files == 1 {
				fw = "file"
			}
			if b.count == 1 {
				mw = "match"
			}
			result = append(result, fmt.Sprintf("  %s: %d %s across %d %s", label, b.count, mw, b.files, fw))
		}
	}
	if len(noFile) > 0 {
		result = append(result, "")
		var binary, errOther, plain []string
		for _, ln := range noFile {
			switch {
			case strings.HasPrefix(ln, "Binary file ") && strings.Contains(ln, " matches"):
				binary = append(binary, ln)
			case ptIsErrorOrFailureLine(vis, ln, false, true):
				errOther = append(errOther, ln)
			default:
				plain = append(plain, ln)
			}
		}
		result = append(result, binary...)
		result = append(result, errOther...)
		result = append(result, plain[:min(10, len(plain))]...)
		if len(plain) > 10 {
			result = append(result, fmt.Sprintf("... %d more non-file lines (lines 11-%d of non-file output) omitted ...", len(plain)-10, len(plain)))
		}
	}
	total := 0
	for _, f := range files {
		total += len(f.lines)
	}
	head := fmt.Sprintf("[Search results: %d matches across %d files. ALL matching filenames listed; up to %d matches per file "+
		"shown for the first %d files. Other match content omitted.]", total, len(files), maxPer, maxFiles)
	return strings.Join(append([]string{head}, result...), "\n"), true
}

// ptCompressSearchResults is bash_compress._compress_search_results.
func ptCompressSearchResults(re *ptSearchRegexps, vis *ptVisRegexps, output, command string) (string, bool) {
	if output == "" {
		return output, true
	}
	if len(pySplitlines(pyStrip(output))) < 30 {
		return output, true
	}
	if pyCaseRisky(command) {
		return "", false
	}
	lines := pySplitlines(pyStrip(ptStripANSI(output)))
	if len(lines) < 30 {
		return output, true
	}
	var files []ptSearchFile
	index := map[string]int{}
	var noFile []string
	for _, ln := range lines {
		m := pyMatch(re.fileLine, ln)
		if m == nil {
			noFile = append(noFile, ln)
			continue
		}
		name, _, _, _ := pyreGroup(m, 1)
		i, seen := index[name]
		if !seen {
			i = len(files)
			index[name] = i
			files = append(files, ptSearchFile{name: name})
		}
		files[i].lines = append(files[i].lines, ln)
	}
	if len(files) == 0 {
		return output, true
	}
	return ptRenderSearchResults(re, vis, files, noFile, command)
}

// ptLooksLikeStackTrace is bash_compress._looks_like_stack_trace.
func ptLooksLikeStackTrace(re *ptSearchRegexps, text string) bool {
	return len(pySplitlines(text)) >= 15 && pySearch(re.stackMarkers, text) != nil
}

// ptCompressStackTrace is bash_compress._compress_stack_trace.
func ptCompressStackTrace(re *ptSearchRegexps, output string) string {
	lines := pySplitlines(output)
	if len(lines) < 15 {
		return output
	}
	var exc, frames []string
	in := false
	for _, line := range lines {
		st := pyStrip(line)
		if strings.HasPrefix(st, "Traceback") || strings.HasPrefix(st, "Exception in thread") {
			in = true
			exc = append(exc, line)
			continue
		}
		isFrame := strings.HasPrefix(st, "File ") || strings.HasPrefix(st, "at ") || pyMatch(re.stackFrame, line) != nil
		if in && !isFrame {
			if st != "" && !strings.HasPrefix(st, "...") {
				exc = append(exc, line)
			}
			continue
		}
		if in {
			frames = append(frames, line)
		} else {
			exc = append(exc, line)
		}
	}
	if len(frames) == 0 {
		return output
	}
	keep := frames[:min(20, len(frames))]
	out := append(append([]string(nil), exc...), keep...)
	if omitted := len(frames) - len(keep); omitted > 0 {
		out = append(out, fmt.Sprintf("... (%d stack frames omitted)", omitted))
	}
	result := strings.Join(out, "\n")
	if float64(pyStrLen(result)) >= float64(pyStrLen(output))*0.9 {
		return output
	}
	return result
}
