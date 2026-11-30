package main

// pt_shlex.go: CPython's shlex.shlex(s, posix=True) with whitespace_split=True,
// as used by shlex.split(s, comments=...) and by shlex.shlex(s, posix=True,
// punctuation_chars=...) (read_token, Python 3.8+ semantics).

import "strings"

// ptShlexOpts tokenizes s. comments: "#" starts a comment to end of line.
// punct: punctuation characters (runs of them form their own tokens).
func ptShlexOpts(s string, comments bool, punct string) ([]string, error) {
	rs := []rune(s)
	isWS := func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }
	isPunct := func(r rune) bool { return punct != "" && strings.ContainsRune(punct, r) }
	isComment := func(r rune) bool { return comments && r == '#' }
	var out []string
	pos := 0
	var pushback []rune
	next := func() (rune, bool) {
		if len(pushback) > 0 {
			r := pushback[len(pushback)-1]
			pushback = pushback[:len(pushback)-1]
			return r, true
		}
		if pos >= len(rs) {
			return 0, false
		}
		r := rs[pos]
		pos++
		return r, true
	}
	skipLine := func() {
		for pos < len(rs) && rs[pos] != '\n' {
			pos++
		}
		if pos < len(rs) {
			pos++
		}
	}
	const (
		stWS   = ' '
		stWord = 'a'
		stPun  = 'c'
	)
	for {
		state := rune(stWS)
		escaped := rune(stWord)
		var tok strings.Builder
		quoted := false
		eof := false
	loop:
		for {
			r, ok := next()
			switch {
			case state == stWS:
				switch {
				case !ok:
					eof = true
					break loop
				case isWS(r):
					if tok.Len() > 0 || quoted {
						break loop
					}
				case isComment(r):
					skipLine()
				case r == '\\':
					escaped, state = stWord, '\\'
				case isPunct(r):
					tok.WriteRune(r)
					state = stPun
				case r == '\'' || r == '"':
					state = r
				default:
					tok.WriteRune(r)
					state = stWord
				}
			case state == '\'' || state == '"':
				quoted = true
				if !ok {
					return nil, errShlex // No closing quotation
				}
				switch {
				case r == state:
					state = stWord
				case r == '\\' && state == '"':
					escaped, state = state, '\\'
				default:
					tok.WriteRune(r)
				}
			case state == '\\':
				if !ok {
					return nil, errShlex // No escaped character
				}
				if (escaped == '\'' || escaped == '"') && r != '\\' && r != escaped {
					tok.WriteRune('\\')
				}
				tok.WriteRune(r)
				state = escaped
			default: // 'a' or 'c'
				switch {
				case !ok:
					eof = true
					break loop
				case isWS(r):
					state = stWS
					if tok.Len() > 0 || quoted {
						break loop
					}
				case isComment(r):
					skipLine()
					state = stWS
					if tok.Len() > 0 || quoted {
						break loop
					}
				case state == stPun:
					if isPunct(r) {
						tok.WriteRune(r)
					} else {
						if !isWS(r) {
							pushback = append(pushback, r)
						}
						break loop
					}
				case r == '\'' || r == '"':
					state = r
				case r == '\\':
					escaped, state = stWord, '\\'
				case !isPunct(r):
					tok.WriteRune(r)
				default:
					pushback = append(pushback, r)
					if tok.Len() > 0 || quoted {
						break loop
					}
					state = stWS
				}
			}
		}
		if tok.Len() > 0 || quoted {
			out = append(out, tok.String())
		} else if eof {
			return out, nil
		}
		if eof {
			return out, nil
		}
	}
}
