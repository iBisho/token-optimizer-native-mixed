package main

// ups_casefold.go: str.casefold() for text with non-ASCII characters.
//
// The callers only COMPARE casefolded strings (the project-path filters of the
// continuity hint: _norm in _checkpoint_in_project and _cwd_roots), so what
// matters is the equivalence: casefold(a) == casefold(b) exactly when
// upsCasefold(a) == upsCasefold(b). Unicode's simple case folding (the C and S
// lines of CaseFolding.txt) is the equivalence classes of Go's
// unicode.SimpleFold orbits, and a class representative needs no particular
// spelling, so the smallest member of the orbit stands for the class (an ASCII
// class is spelled lower case, which is also what the ASCII fast path gives).
//
// What stays out: the full foldings of CaseFolding.txt (the F lines: ß to ss,
// ligatures, Greek with ypogegrammeni, ...) change the length of the string, so
// the characters that have one hand off, as do text Go and the running CPython
// may classify differently (a newer Unicode version) and invalid UTF-8. A
// class of three or more characters (Greek kappa and its variant, sigma and
// final sigma, the Kelvin sign) is still one class under simple folding.

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// upsFullFoldRune reports a character with a full (F) case folding.
func upsFullFoldRune(r rune) bool {
	switch {
	case r == 0xDF, r == 0x130, r == 0x149, r == 0x1F0, r == 0x390, r == 0x3B0, r == 0x587, r == 0x1E9E:
		return true
	case r >= 0x1E96 && r <= 0x1E9A:
		return true
	case r >= 0x1F50 && r <= 0x1F57, r >= 0x1F80 && r <= 0x1FAF:
		return true
	case r >= 0x1FB2 && r <= 0x1FB7, r == 0x1FBC, r >= 0x1FC2 && r <= 0x1FC7, r == 0x1FCC,
		r >= 0x1FD2 && r <= 0x1FD7, r >= 0x1FE2 && r <= 0x1FE7, r >= 0x1FF2 && r <= 0x1FF7, r == 0x1FFC:
		return true
	case r >= 0xFB00 && r <= 0xFB06, r >= 0xFB13 && r <= 0xFB17:
		return true
	}
	return false
}

// upsFoldClass is the class representative of one non-ASCII rune.
func upsFoldClass(r rune) rune {
	if r < 0x80 {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}
	if upsFullFoldRune(r) {
		ptQFail("str.casefold() of a character with a full case folding")
	}
	least := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if f < least {
			least = f
		}
	}
	if least < 0x80 && least >= 'A' && least <= 'Z' {
		least += 'a' - 'A'
	}
	return least
}

// upsCasefoldNonASCII is str.casefold() for a string that has a non-ASCII
// character, as a comparison key.
func upsCasefoldNonASCII(s string) string {
	if !utf8.ValidString(s) || pyUnicodeRisky(s) {
		ptQFail("str.casefold() of text this port cannot case-fold exactly")
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		b.WriteRune(upsFoldClass(r))
	}
	return b.String()
}
