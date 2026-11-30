package main

import (
	"strings"
	"testing"
)

// Expectations derived from pipe_file_compress.has_explicit_output_limit and
// large_output_policy.is_deliberate_content_read (and the commands in
// tests/test_pipe_file_compress.py, tests/test_c8_regressions.py).
func TestPtHasExplicitOutputLimit(t *testing.T) {
	re := ptGateRegex()
	if re == nil {
		t.Fatal("gate regexps refused")
	}
	cases := map[string]bool{
		"rg 'TODO' src/ | head -n 50":      true,
		"grep foo src/ | tail -n 30":       true,
		"rg 'TODO' src/ | head -50":        false, // legacy -50 only with strict_legacy_num
		"sed -n '10,40p' src/app.py":       true,
		"sed -n 10,40p src/app.py":         true,
		"sed '10,40p' f":                   true, // range script
		"sed s/a/b/ f":                     false,
		"head -c 100 f":                    true,
		"git -C repo log | tail --lines=5": true,
		"grep -n foo x":                    false,
		"ls > out.txt | head -n 1":         true, // the unsafe first stage is skipped, not fatal
		"echo $(head -n 1 f)":              true, // tokenizer gives up: regex fallback
		"head file":                        false,
		"cat f.py | sed -n '1,50p'":        true,
		"FOO=1 head -n3 f":                 true,
	}
	for cmd, want := range cases {
		if got := ptHasExplicitOutputLimit(re, cmd); got != want {
			t.Errorf("%q: got %v want %v", cmd, got, want)
		}
	}
}

func TestPtIsDeliberateContentRead(t *testing.T) {
	re := ptGateRegex()
	cases := map[string]bool{
		"git log | head -20":             false,
		"du -sh * | sort -rh | head -20": false,
		"cat a.py":                       true,
		"cd repo && cat a.py b.py":       true,
		"jq . f.json":                    true,
		`python3 -c "print(1)"`:          true,
		"nl x | wc -l":                   false,
		"cd repo":                        false,
		"FOO=1 bat a.md":                 true,
		"node -e 'console.log(1)'":       true,
	}
	for cmd, want := range cases {
		if got := ptIsDeliberateContentRead(re, cmd); got != want {
			t.Errorf("%q: got %v want %v", cmd, got, want)
		}
	}
}

func TestPtTokenizeShell(t *testing.T) {
	toks := ptTokenizeShell(`grep "a|b" x 2>&1 | head -n 5 >/dev/null`)
	var got []string
	for _, tk := range toks {
		got = append(got, tk.s)
	}
	want := []string{"grep", "a|b", "x", "2>&1", "|", "head", "-n", "5", ">", "/dev/null"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("got %q", got)
	}
	for _, bad := range []string{"a && b || c", "x &", "a\nb", "echo `x`", "(a)", "cat <<EOF", "'open"} {
		if ptTokenizeShell(bad) != nil {
			t.Errorf("%q: want None", bad)
		}
	}
}

func TestPtBashGate(t *testing.T) {
	long := strings.Repeat("line of text\n", 20)
	cases := []struct {
		cmd, out     string
		gate, reason string
		ok           bool
	}{
		{"ls -la", "[Full result archived (9 chars)]\n" + long, "already_compressed", "marker", true},
		{"tail -n 50 app.log", long, "not_read_only", "explicit_limit", true},
		{"cat app.log", long, "cat", "", false}, // the cat re-read path (pt_cat.go)
		{"jq . data.json", long, "not_read_only", "deliberate_read", true},
		{"git log --oneline", long, "compress", "", false}, // compression pipeline
	}
	for _, c := range cases {
		g, r, ok := ptBashGate(c.cmd, c.out)
		if g != c.gate || r != c.reason || ok != c.ok {
			t.Errorf("%q: got %s %s %v", c.cmd, g, r, ok)
		}
	}
	if ptTokensOf("abcd") != 2 || ptTokensOf("") != 0 {
		t.Error("tokens_of")
	}
}
