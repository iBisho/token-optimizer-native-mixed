package main

// pt_compress_core.go: bash_compress slice 4b-1, the line-preservation
// helpers compress() runs before any handler: _find_preserved_lines
// (credential and error lines), _find_distinctive_lines (rare identifiers),
// with _TOKEN_PATTERNS (credential_patterns.PATTERNS_ONLY) and
// _FOREIGN_ERROR_PATTERNS.

import (
	"sync"
	"unicode"

	"github.com/dlclark/regexp2"
)

// ptCredentialPatterns is credential_patterns.PATTERNS_ONLY (the built-ins,
// compiled once by the redaction engine); nil when the engine is unavailable.
func ptCredentialPatterns() []*regexp2.Regexp {
	e, err := rdEngineGet()
	if err != nil {
		return nil
	}
	out := make([]*regexp2.Regexp, 0, len(e.pats))
	for _, p := range e.pats {
		out = append(out, p.re)
	}
	return out
}

var (
	ptCoreOnce                   sync.Once
	ptForeignPats                []*regexp2.Regexp
	ptDistinctiveRe, ptBareNumRe *regexp2.Regexp
	ptCoreErr                    error
)

func ptCoreRegex() bool {
	ptCoreOnce.Do(func() {
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyCompile(p, fl)
			if err != nil && ptCoreErr == nil {
				ptCoreErr = err
			}
			return re
		}
		for _, p := range []struct {
			s  string
			fl int
		}{
			{`\bfout\s*[:：]`, reI}, {`\bfel\s*[:：]`, reI}, {`\bvirhe\s*[:：]`, reI}, {`\bhiba\s*[:：]`, reI},
			{`\bhata\s*[:：]`, reI}, {`\berro\s*[:：]`, reI}, {`\bblad\s*[:：]`, reI}, {"lỗi\\s*[:：]", reI},
			{"ข้อผิดพลาด", 0}, {"שגיאה", 0},
			{"خطأ", 0}, {"خطا", 0}, {`^\s*[X✗✖]\s+`, 0},
		} {
			ptForeignPats = append(ptForeignPats, c(p.s, p.fl))
		}
		ptDistinctiveRe = c(`[A-Za-z0-9][A-Za-z0-9._:/@\-]{5,}`, 0)
		ptBareNumRe = c(`^[0-9][0-9:.\-T/]*$`, 0)
	})
	return ptCoreErr == nil && ptThrashRegex() != nil && ptCredentialPatterns() != nil
}

// ptErrorAndForeignPatterns is _ERROR_STDERR_PATTERNS + _FOREIGN_ERROR_PATTERNS.
func ptErrorAndForeignPatterns() []*regexp2.Regexp {
	return append(append([]*regexp2.Regexp(nil), ptThrashRegex().stderrPats...), ptForeignPats...)
}

// ptFindPreservedLines is bash_compress._find_preserved_lines.
func ptFindPreservedLines(text string, isSearch bool) map[int]bool {
	creds := ptCredentialPatterns()
	errPats := ptThrashRegex().stderrPats
	out := map[int]bool{}
	for i, line := range pySplitlines(text) {
		hit := false
		for _, p := range creds {
			if pySearch(p, line) != nil {
				hit = true
				break
			}
		}
		if hit {
			out[i] = true
			continue
		}
		if isSearch && ptIsSearchMatchLine(line) {
			continue
		}
		for _, p := range errPats {
			if pySearch(p, line) != nil {
				hit = true
				break
			}
		}
		if !hit {
			for _, p := range ptForeignPats {
				if pySearch(p, line) != nil {
					hit = true
					break
				}
			}
		}
		if hit {
			out[i] = true
		}
	}
	return out
}

// ptFindDistinctiveLines is _find_distinctive_lines(text) with its defaults.
func ptFindDistinctiveLines(text string) map[int]bool {
	lines := pySplitlines(text)
	n := len(lines)
	if n < 8 {
		return map[int]bool{}
	}
	toksets := make([]map[string]bool, n)
	df := map[string]int{}
	for i, ln := range lines {
		toks := map[string]bool{}
		for _, m := range pyFindAll(ptDistinctiveRe, ln) {
			t := m.String()
			if pyMatch(ptBareNumRe, t) != nil {
				continue
			}
			alpha := false
			for _, r := range t {
				if unicode.IsLetter(r) {
					alpha = true
					break
				}
			}
			if !alpha {
				continue
			}
			toks[t] = true
		}
		toksets[i] = toks
		for t := range toks {
			df[t]++
		}
	}
	out := map[int]bool{}
	for i, toks := range toksets {
		for t := range toks {
			if df[t] <= 2 {
				out[i] = true
				break
			}
		}
	}
	if float64(len(out)) > float64(n)*0.30 {
		return map[int]bool{}
	}
	return out
}

// ptMergeSets returns a | b.
func ptMergeSets(a, b map[int]bool) map[int]bool {
	out := map[int]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}
