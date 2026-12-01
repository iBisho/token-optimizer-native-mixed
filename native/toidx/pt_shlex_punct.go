package main

// pt_shlex_punct.go: shlex.shlex(s, posix=True, punctuation_chars=True) with
// whitespace_split = True (bash_compress._detect_pattern's re-tokenizing of a
// command that holds a `|` inside a token): the CPython 3.12+ read_token state
// machine, list(lexer). Unlike shlex.split, a lexer built directly keeps the
// default comment character `#`.

import "errors"

var errShlexPunct = errors.New("shlex ValueError")

const ptShlexPunctChars = "();<>|&"

func ptShlexPunctIs(r rune) bool {
	for _, c := range ptShlexPunctChars {
		if r == c {
			return true
		}
	}
	return false
}

// ptShlexPunct returns the tokens of list(lexer), or errShlexPunct for the
// ValueErrors ("No closing quotation", "No escaped character").
func ptShlexPunct(s string) ([]string, error) {
	rs := []rune(s)
	pos := 0
	var pushback []rune // _pushback_chars, a stack
	read := func() (rune, bool) {
		if n := len(pushback); n > 0 {
			c := pushback[n-1]
			pushback = pushback[:n-1]
			return c, true
		}
		if pos >= len(rs) {
			return 0, false
		}
		c := rs[pos]
		pos++
		return c, true
	}
	skipLine := func() { // instream.readline(): through the next newline
		for pos < len(rs) {
			c := rs[pos]
			pos++
			if c == '\n' {
				return
			}
		}
	}
	isWS := func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }
	isQuote := func(r rune) bool { return r == '\'' || r == '"' }

	state := ' ' // the lexer's state persists between tokens
	eof := false
	var out []string
	for {
		// read_token
		quoted := false
		escapedState := ' '
		var tok []rune
		emitted := false
		for !emitted {
			c, ok := read()
			if !ok && state == ' ' || !ok && (state == 'a' || state == 'c') {
				state = 0
				eof = true
				break
			}
			switch {
			case state == 0:
				eof = true
				emitted = true
			case state == ' ':
				switch {
				case isWS(c):
					if len(tok) > 0 || quoted {
						emitted = true
					}
				case c == '#':
					skipLine()
				case c == '\\':
					escapedState = 'a'
					state = '\\'
				case ptShlexPunctIs(c):
					tok = append(tok[:0], c)
					state = 'c'
				case isQuote(c):
					state = c
				default: // wordchars and whitespace_split alike
					tok = append(tok[:0], c)
					state = 'a'
				}
			case isQuote(state):
				quoted = true
				if !ok {
					return nil, errShlexPunct
				}
				switch {
				case c == state:
					state = 'a'
				case c == '\\' && state == '"':
					escapedState = state
					state = '\\'
				default:
					tok = append(tok, c)
				}
			case state == '\\':
				if !ok {
					return nil, errShlexPunct
				}
				if isQuote(escapedState) && c != state && c != escapedState {
					tok = append(tok, state)
				}
				tok = append(tok, c)
				state = escapedState
			default: // 'a' or 'c'
				switch {
				case isWS(c):
					state = ' '
					if len(tok) > 0 || quoted {
						emitted = true
					}
				case c == '#':
					skipLine()
					state = ' '
					if len(tok) > 0 || quoted {
						emitted = true
					}
				case state == 'c':
					if ptShlexPunctIs(c) {
						tok = append(tok, c)
					} else {
						pushback = append(pushback, c)
						state = ' '
						emitted = true
					}
				case isQuote(c):
					state = c
				case c == '\\':
					escapedState = 'a'
					state = '\\'
				case !ptShlexPunctIs(c):
					tok = append(tok, c)
				default:
					pushback = append(pushback, c)
					state = ' '
					if len(tok) > 0 || quoted {
						emitted = true
					}
				}
			}
		}
		if eof && len(tok) == 0 && !quoted {
			return out, nil
		}
		out = append(out, string(tok))
		if eof {
			return out, nil
		}
	}
}
