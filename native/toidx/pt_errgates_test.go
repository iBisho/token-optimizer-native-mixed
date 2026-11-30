package main

import (
	"strings"
	"testing"
)

func TestPtStripANSI(t *testing.T) {
	in := "\x1b[31mred\x1b[0m and \x1b]8;;http://x\x07link\x1b]8;;\x07 done"
	if got := ptStripANSI(in); got != "red and link done" {
		t.Fatalf("got %q", got)
	}
}

func TestPtIsSearchMatchLine(t *testing.T) {
	if !ptErrGateRegex() {
		t.Fatal("regexps refused")
	}
	cases := map[string]bool{
		"src/app.py:12:    raise ValueError('x')": true,
		"C:/repo/a.go:3:x":                        true,
		"rg: foo: No such file":                   false,
		`  File "x.py", line 3, in f`:             false,
		"12:34:56":                                false, // the "file" is digits
		"Error in file:10: bad":                   false,
		"no colon here":                           false,
		"error:12:x":                              false, // diagnostic prefix
	}
	for line, want := range cases {
		if got := ptIsSearchMatchLine(line); got != want {
			t.Errorf("%q: got %v want %v", line, got, want)
		}
	}
}

func TestPtReadOnlyErrorGate(t *testing.T) {
	one := int64(1)
	zero := int64(0)
	long := strings.Repeat("ordinary output line here\n", 30)
	errs := strings.Repeat("Error: failed to open thing\nok line\n", 20) // 500+ characters
	grepHits := strings.Repeat("src/a.py:10: error: something\n", 30)
	cases := []struct {
		cmd, out, errS string
		code           *int64
		nz             bool
		want           string
		ok             bool
	}{
		{"git log", long, "fatal: bad revision", nil, false, "failed_command", true},
		{"git log", long, "", &one, true, "failed_command", true},
		{"git log", long, "", &zero, false, "compress", false},
		{"ls -la", errs, "", nil, false, "error_words", true},
		{"grep -rn error src", grepHits, "", nil, false, "compress", false}, // search hits are not failures
		{"ls -la", grepHits, "", nil, false, "error_words", true},           // ...unless the command is not a search
	}
	for _, c := range cases {
		got, ok := ptReadOnlyErrorGate(c.cmd, c.out, c.errS, c.code, c.nz)
		if got != c.want || ok != c.ok {
			t.Errorf("%q / %q: got %q %v want %q %v", c.cmd, c.errS, got, ok, c.want, c.ok)
		}
	}
	if g, r, ok := ptBashGateFull("git log", long, "fatal: bad revision", nil, false); !ok || g != "error_or_short" || r != "failed_command" {
		t.Errorf("gate: %s %s %v", g, r, ok)
	}
}
