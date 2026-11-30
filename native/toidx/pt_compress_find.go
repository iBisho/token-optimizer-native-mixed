package main

// pt_compress_find.go: bash_compress slice 5d-3a, the "find" pattern
// (_compress_find: directory grouping, noise-tree collapse, the recount
// check) and "find_raw" (returned unchanged).

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

type ptFindRegexps struct {
	needsQuote, shlexUnsafe, ctrl, columns, optO, recount *regexp2.Regexp
}

var (
	ptFindOnce sync.Once
	ptFindRe   *ptFindRegexps
)

func ptFindRegex() *ptFindRegexps {
	ptFindOnce.Do(func() {
		var firstErr error
		c := func(p string) *regexp2.Regexp {
			re, err := pyCompile(p, 0)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptFindRegexps{
			needsQuote: c("[\\s'\"\\\\$`*?\\[\\](){}<>|&;#~!]"),
			// shlex._find_unsafe is re.compile(r'[^\w@%+=:,./-]', re.ASCII).
			shlexUnsafe: c(`[^A-Za-z0-9_@%+=:,./-]`),
			ctrl:        c(`[\x00-\x1f\x7f]`),
			columns:     c(`^\S+\s{2,}\S`),
			optO:        c(`-O\d`),
			recount:     c(`\((\d+)`),
		}
		if firstErr == nil {
			ptFindRe = r
		}
	})
	return ptFindRe
}

var ptFindNoiseDirs = map[string]bool{".git": true, "node_modules": true, "__pycache__": true, ".venv": true, "venv": true,
	".tox": true, ".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true, ".next": true, ".gradle": true,
	"target": true, ".idea": true}
var ptFindSearchPreds = map[string]bool{"-name": true, "-iname": true, "-path": true, "-ipath": true, "-wholename": true,
	"-iwholename": true, "-regex": true, "-iregex": true}
var ptFindGlobalOpts = map[string]bool{"-H": true, "-L": true, "-P": true, "-E": true, "-X": true, "-x": true, "-s": true, "-d": true}

// pyShlexQuote is shlex.quote.
func pyShlexQuote(re *ptFindRegexps, s string) string {
	if s == "" {
		return "''"
	}
	if pySearch(re.shlexUnsafe, s) == nil {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func ptFindName(re *ptFindRegexps, name string) string {
	if pySearch(re.needsQuote, name) != nil {
		return pyShlexQuote(re, name)
	}
	return name
}

func ptFindExt(name string) string {
	base := name
	if i := strings.LastIndex(name, "/"); i >= 0 {
		base = name[i+1:]
	}
	if strings.Contains(strings.TrimLeft(base, "."), ".") {
		return "*." + base[strings.LastIndex(base, ".")+1:]
	}
	return "(no ext)"
}

// ptFindSummary is _find_summary(label, names, with_examples=True, unit,
// unit_many, count).
func ptFindSummary(re *ptFindRegexps, label string, names []string, unit, unitMany string, count int) string {
	exts := map[string]int{}
	var order []string
	for _, n := range names {
		e := ptFindExt(n)
		if _, ok := exts[e]; !ok {
			order = append(order, e)
		}
		exts[e]++
	}
	sort.SliceStable(order, func(a, b int) bool {
		if exts[order[a]] != exts[order[b]] {
			return exts[order[a]] > exts[order[b]]
		}
		return order[a] < order[b]
	})
	var shown []string
	for _, e := range order[:min(4, len(order))] {
		shown = append(shown, fmt.Sprintf("%s x%d", e, exts[e]))
	}
	s := strings.Join(shown, ", ")
	if len(order) > 4 {
		s += ", " + ptPlural(len(order)-4, "other type", "other types")
	}
	text := "* " + ptFindName(re, label) + " (" + ptPlural(count, unit, unitMany)
	if s != "" {
		text += ": " + s + ")"
	} else {
		text += ")"
	}
	if len(names) > 0 {
		var ex []string
		for _, n := range names[:min(3, len(names))] {
			ex = append(ex, ptFindName(re, n))
		}
		text += " e.g. " + strings.Join(ex, " ")
	}
	return text
}

// ptFindCommandScope is _find_command_scope (roots nil = None).
func ptFindCommandScope(re *ptFindRegexps, command string) ([]string, bool) {
	if command == "" {
		return nil, false
	}
	toks, err := ptShlexSplit(command)
	if err != nil {
		return nil, false
	}
	for i, t := range toks {
		if t == "|" {
			toks = toks[:i]
			break
		}
	}
	idx := -1
	for i, t := range toks {
		if t == "find" {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, false
	}
	rest := toks[idx+1:]
	i := 0
	for i < len(rest) {
		t := rest[i]
		if ptFindGlobalOpts[t] || pyFullmatch(re.optO, t) != nil {
			i++
		} else if t == "-D" {
			i += 2
		} else {
			break
		}
	}
	var roots []string
	for i < len(rest) && !(strings.HasPrefix(rest[i], "-") || ptIn(rest[i], "(", "!", ")")) {
		roots = append(roots, rest[i])
		i++
	}
	search := false
	if i < len(rest) {
		for _, t := range rest[i:] {
			if ptFindSearchPreds[t] {
				search = true
			}
		}
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	return roots, search
}

func ptNormComponents(p string) (bool, []string) {
	var parts []string
	for _, s := range strings.Split(p, "/") {
		if s != "" && s != "." {
			parts = append(parts, s)
		}
	}
	return strings.HasPrefix(p, "/"), parts
}

func ptUnder(root, path string) bool {
	ra, r := ptNormComponents(root)
	pa, p := ptNormComponents(path)
	if ra != pa || len(p) < len(r) {
		return false
	}
	for i := range r {
		if p[i] != r[i] {
			return false
		}
	}
	return true
}

// ptFindRecount is _find_recount.
func ptFindRecount(re *ptFindRegexps, text string, paths []string) bool {
	expected := map[string]bool{}
	for _, p := range paths {
		expected[p] = true
	}
	seen := map[string]bool{}
	total := 0
	lines := strings.Split(text, "\n")[1:]
	for _, ln := range lines {
		switch {
		case strings.HasPrefix(ln, "* "):
			t, err := ptShlexSplit(ln[2:])
			if err != nil || len(t) < 2 {
				return false
			}
			m := pyFullmatch(re.recount, t[1])
			if m == nil {
				return false
			}
			g, _, _, _ := pyreGroup(m, 1)
			n, err := strconv.Atoi(g)
			if err != nil {
				return false
			}
			total += n
		case strings.HasPrefix(ln, "= "):
			t, err := ptShlexSplit(ln[2:])
			if err != nil {
				return false
			}
			for _, name := range t {
				if !expected[name] || seen[name] {
					return false
				}
				seen[name] = true
				total++
			}
		default:
			t, err := ptShlexSplit(ln)
			if err != nil || len(t) == 0 {
				return false
			}
			for _, name := range t[1:] {
				full := t[0] + strings.TrimSuffix(name, "/")
				if !expected[full] || seen[full] {
					return false
				}
				seen[full] = true
				total++
			}
		}
	}
	return total == len(paths)
}

// ptCompressFind is bash_compress._compress_find; ok=false when this port
// is not sure.
func ptCompressFind(re *ptFindRegexps, gre *ptGitRegexps, output, command string) (string, bool) {
	if pySearch(gre.ambiguous, output) != nil {
		return output, true
	}
	var paths []string
	for _, ln := range strings.Split(output, "\n") {
		if ln != "" {
			paths = append(paths, ln)
		}
	}
	if len(paths) < 40 || len(paths) > 50000 {
		return output, true
	}
	uniq := map[string]bool{}
	for _, p := range paths {
		uniq[p] = true
	}
	if len(uniq) != len(paths) {
		return output, true
	}
	for _, p := range paths {
		if pyStrLen(p) > 1024 || p != pyStrip(p) || strings.HasPrefix(p, "find:") || pySearch(re.ctrl, p) != nil ||
			strings.Contains(p, "//") || (pyStrLen(p) > 1 && strings.HasSuffix(p, "/")) || pyMatch(re.columns, p) != nil {
			return output, true
		}
	}
	roots, search := ptFindCommandScope(re, command)
	if roots != nil {
		var prefixes []string
		for _, r := range roots {
			x := strings.TrimRight(r, "/")
			if x == "" {
				x = "/"
			}
			prefixes = append(prefixes, x)
		}
		for _, p := range paths {
			okp := false
			for _, r := range prefixes {
				pre := r
				if !strings.HasSuffix(r, "/") {
					pre = r + "/"
				}
				if p == r || strings.HasPrefix(p, pre) {
					okp = true
					break
				}
			}
			if !okp {
				return output, true
			}
		}
	} else {
		forms := map[string]bool{}
		for _, p := range paths {
			switch {
			case strings.HasPrefix(p, "/"):
				forms["abs"] = true
			case strings.Split(p, "/")[0] == ".":
				forms["dot"] = true
			default:
				forms["rel"] = true
			}
		}
		if len(forms) != 1 {
			return output, true
		}
	}
	keep := 8
	if search {
		keep = 40
	}
	noise := map[string][]string{}
	groups := map[string][]string{}
	var special []string
	dirSet := map[string]bool{}
	for _, p := range paths {
		d := p
		for strings.Contains(d, "/") {
			d = d[:strings.LastIndex(d, "/")]
			if d == "" {
				break
			}
			dirSet[d] = true
		}
		if p == "." || p == "/" || (!strings.HasPrefix(p, "/") && !strings.Contains(p, "/")) {
			special = append(special, p)
			continue
		}
		parts := strings.Split(p, "/")
		cut := -1
		if !search {
			for i, comp := range parts {
				if ptFindNoiseDirs[comp] {
					cut = i
					break
				}
			}
		}
		root := ""
		if cut >= 0 {
			root = strings.Join(parts[:cut+1], "/")
			if roots != nil {
				for _, r := range roots {
					if ptUnder(root, r) {
						cut = -1
						break
					}
				}
			}
		}
		if cut >= 0 {
			noise[root] = append(noise[root], strings.Join(parts[cut+1:], "/"))
			continue
		}
		parent := p[:strings.LastIndex(p, "/")]
		if parent == "" {
			parent = "/"
		}
		groups[parent] = append(groups[parent], parts[len(parts)-1])
	}
	var out []string
	collapsed, collapsedTotal := false, 0
	if len(special) > 0 {
		var s []string
		for _, x := range special {
			s = append(s, ptFindName(re, x))
		}
		out = append(out, "= "+strings.Join(s, " "))
	}
	parents := make([]string, 0, len(groups))
	for k := range groups {
		parents = append(parents, k)
	}
	sort.Strings(parents)
	for _, parent := range parents {
		names := groups[parent]
		label := parent
		if !strings.HasSuffix(label, "/") {
			label += "/"
		}
		if len(names) <= keep {
			disp := []string{ptFindName(re, label)}
			for _, n := range names {
				base := parent
				if parent == "/" {
					base = ""
				}
				if dirSet[base+"/"+n] {
					n += "/"
				}
				disp = append(disp, ptFindName(re, n))
			}
			out = append(out, strings.Join(disp, " "))
		} else {
			collapsed = true
			collapsedTotal += len(names)
			out = append(out, ptFindSummary(re, label, names, "entry", "entries", len(names)))
		}
	}
	nroots := make([]string, 0, len(noise))
	for k := range noise {
		nroots = append(nroots, k)
	}
	sort.Strings(nroots)
	for _, root := range nroots {
		collapsed = true
		members := noise[root]
		collapsedTotal += len(members)
		var named []string
		for _, m := range members {
			if m != "" {
				named = append(named, m)
			}
		}
		out = append(out, ptFindSummary(re, root+"/", named, "path collapsed", "paths collapsed", len(members)))
	}
	head := fmt.Sprintf("[find: %s total, grouped by directory; a name ending in / has its own children listed in that directory's group.",
		ptPlural(len(paths), "path", "paths"))
	if len(special) > 0 {
		head += " A line starting with = lists top-level paths such as the search root itself."
	}
	if collapsed {
		head += fmt.Sprintf(" Lines starting with * are collapsed groups (%d files collapsed in collapsed groups): they show a count, a type "+
			"breakdown and a few example names only, not every entry.", collapsedTotal)
	}
	head += " The full original output is recoverable.]"
	result := head + "\n" + strings.Join(out, "\n")
	if !ptFindRecount(re, result, paths) {
		return output, true
	}
	return result, true
}
