package main

// prr_delta.go: delta_diff.compute_delta for the Read hook's delta mode, with a
// port of difflib.unified_diff (SequenceMatcher with autojunk, grouped opcodes
// with one line of context) so the compact diff of a changed file is the one
// Python builds.

import (
	"sort"
	"strconv"
	"strings"
)

const (
	prrMaxDeltaChars = 1500
	prrMaxDeltaLines = 2000
)

// prrSplitKeepEnds is str.splitlines(keepends=True).
func prrSplitKeepEnds(s string) []string {
	var out []string
	rs := []rune(s)
	start := 0
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, string(rs[start:i+1]))
			start = i + 1
		case '\r':
			if i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			out = append(out, string(rs[start:i+1]))
			start = i + 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

type prrMatch struct{ i, j, k int }

type prrOpcode struct {
	tag            string
	i1, i2, j1, j2 int
}

// prrSeqMatcher is difflib.SequenceMatcher(None, a, b) with autojunk.
type prrSeqMatcher struct {
	a, b []string
	b2j  map[string][]int
}

func newPrrSeqMatcher(a, b []string) *prrSeqMatcher {
	m := &prrSeqMatcher{a: a, b: b, b2j: map[string][]int{}}
	for i, elt := range b {
		m.b2j[elt] = append(m.b2j[elt], i)
	}
	if n := len(b); n >= 200 {
		ntest := n/100 + 1
		for elt, idxs := range m.b2j {
			if len(idxs) > ntest {
				delete(m.b2j, elt)
			}
		}
	}
	return m
}

func (m *prrSeqMatcher) findLongestMatch(alo, ahi, blo, bhi int) prrMatch {
	besti, bestj, bestsize := alo, blo, 0
	j2len := map[int]int{}
	for i := alo; i < ahi; i++ {
		newj2len := map[int]int{}
		for _, j := range m.b2j[m.a[i]] {
			if j < blo {
				continue
			}
			if j >= bhi {
				break
			}
			k := j2len[j-1] + 1
			newj2len[j] = k
			if k > bestsize {
				besti, bestj, bestsize = i-k+1, j-k+1, k
			}
		}
		j2len = newj2len
	}
	// no junk: extend the best match by every equal neighbour, popular lines included
	for besti > alo && bestj > blo && m.a[besti-1] == m.b[bestj-1] {
		besti, bestj, bestsize = besti-1, bestj-1, bestsize+1
	}
	for besti+bestsize < ahi && bestj+bestsize < bhi && m.a[besti+bestsize] == m.b[bestj+bestsize] {
		bestsize++
	}
	return prrMatch{besti, bestj, bestsize}
}

func (m *prrSeqMatcher) matchingBlocks() []prrMatch {
	la, lb := len(m.a), len(m.b)
	queue := [][4]int{{0, la, 0, lb}}
	var blocks []prrMatch
	for len(queue) > 0 {
		q := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		alo, ahi, blo, bhi := q[0], q[1], q[2], q[3]
		x := m.findLongestMatch(alo, ahi, blo, bhi)
		if x.k > 0 {
			blocks = append(blocks, x)
			if alo < x.i && blo < x.j {
				queue = append(queue, [4]int{alo, x.i, blo, x.j})
			}
			if x.i+x.k < ahi && x.j+x.k < bhi {
				queue = append(queue, [4]int{x.i + x.k, ahi, x.j + x.k, bhi})
			}
		}
	}
	sort.Slice(blocks, func(p, q int) bool {
		if blocks[p].i != blocks[q].i {
			return blocks[p].i < blocks[q].i
		}
		if blocks[p].j != blocks[q].j {
			return blocks[p].j < blocks[q].j
		}
		return blocks[p].k < blocks[q].k
	})
	var out []prrMatch
	i1, j1, k1 := 0, 0, 0
	for _, b := range blocks {
		if i1+k1 == b.i && j1+k1 == b.j {
			k1 += b.k
		} else {
			if k1 > 0 {
				out = append(out, prrMatch{i1, j1, k1})
			}
			i1, j1, k1 = b.i, b.j, b.k
		}
	}
	if k1 > 0 {
		out = append(out, prrMatch{i1, j1, k1})
	}
	return append(out, prrMatch{la, lb, 0})
}

func (m *prrSeqMatcher) opcodes() []prrOpcode {
	var answer []prrOpcode
	i, j := 0, 0
	for _, b := range m.matchingBlocks() {
		tag := ""
		switch {
		case i < b.i && j < b.j:
			tag = "replace"
		case i < b.i:
			tag = "delete"
		case j < b.j:
			tag = "insert"
		}
		if tag != "" {
			answer = append(answer, prrOpcode{tag, i, b.i, j, b.j})
		}
		i, j = b.i+b.k, b.j+b.k
		if b.k > 0 {
			answer = append(answer, prrOpcode{"equal", b.i, i, b.j, j})
		}
	}
	return answer
}

func (m *prrSeqMatcher) groupedOpcodes(n int) [][]prrOpcode {
	codes := m.opcodes()
	if len(codes) == 0 {
		codes = []prrOpcode{{"equal", 0, 1, 0, 1}}
	}
	if c := codes[0]; c.tag == "equal" {
		codes[0] = prrOpcode{c.tag, max(c.i1, c.i2-n), c.i2, max(c.j1, c.j2-n), c.j2}
	}
	if c := codes[len(codes)-1]; c.tag == "equal" {
		codes[len(codes)-1] = prrOpcode{c.tag, c.i1, min(c.i2, c.i1+n), c.j1, min(c.j2, c.j1+n)}
	}
	nn := n + n
	var groups [][]prrOpcode
	var group []prrOpcode
	for _, c := range codes {
		if c.tag == "equal" && c.i2-c.i1 > nn {
			group = append(group, prrOpcode{c.tag, c.i1, min(c.i2, c.i1+n), c.j1, min(c.j2, c.j1+n)})
			groups = append(groups, group)
			group = nil
			c.i1, c.j1 = max(c.i1, c.i2-n), max(c.j1, c.j2-n)
		}
		group = append(group, c)
	}
	if len(group) > 0 && !(len(group) == 1 && group[0].tag == "equal") {
		groups = append(groups, group)
	}
	return groups
}

func prrFormatRange(start, stop int) string {
	beginning := start + 1
	length := stop - start
	if length == 1 {
		return strconv.Itoa(beginning)
	}
	if length == 0 {
		beginning--
	}
	return strconv.Itoa(beginning) + "," + strconv.Itoa(length)
}

// prrUnifiedDiff is list(difflib.unified_diff(a, b, "a/<name>", "b/<name>", n=1)).
func prrUnifiedDiff(a, b []string, fromFile, toFile string, n int) []string {
	var out []string
	started := false
	for _, group := range newPrrSeqMatcher(a, b).groupedOpcodes(n) {
		if !started {
			started = true
			out = append(out, "--- "+fromFile+"\n", "+++ "+toFile+"\n")
		}
		first, last := group[0], group[len(group)-1]
		out = append(out, "@@ -"+prrFormatRange(first.i1, last.i2)+" +"+prrFormatRange(first.j1, last.j2)+" @@\n")
		for _, c := range group {
			if c.tag == "equal" {
				for _, line := range a[c.i1:c.i2] {
					out = append(out, " "+line)
				}
				continue
			}
			if c.tag == "replace" || c.tag == "delete" {
				for _, line := range a[c.i1:c.i2] {
					out = append(out, "-"+line)
				}
			}
			if c.tag == "replace" || c.tag == "insert" {
				for _, line := range b[c.j1:c.j2] {
					out = append(out, "+"+line)
				}
			}
		}
	}
	return out
}

// prrDeltaResult is the (delta_text, stats) pair of compute_delta.
type prrDeltaResult struct {
	text           string
	added, removed int
}

// prrComputeDelta is delta_diff.compute_delta; nil for "no delta".
func prrComputeDelta(oldContent, newContent, filename string) *prrDeltaResult {
	if oldContent == newContent {
		return nil
	}
	oldLines, newLines := prrSplitKeepEnds(oldContent), prrSplitKeepEnds(newContent)
	if len(oldLines) > prrMaxDeltaLines || len(newLines) > prrMaxDeltaLines {
		return nil
	}
	diff := prrUnifiedDiff(oldLines, newLines, "a/"+filename, "b/"+filename, 1)
	if len(diff) == 0 {
		return nil
	}
	added, removed := 0, 0
	for _, line := range diff {
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			added++
		}
		if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
			removed++
		}
	}
	text := filename + ": " + strconv.Itoa(added+removed) + " lines changed (+" + strconv.Itoa(added) + "/-" + strconv.Itoa(removed) + ")\n" + strings.Join(diff, "")
	if pyStrLen(text) > prrMaxDeltaChars {
		return nil
	}
	return &prrDeltaResult{text, added, removed}
}
