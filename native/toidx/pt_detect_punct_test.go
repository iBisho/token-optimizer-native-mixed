package main

import "testing"

// The expectations are what CPython's bash_compress._detect_pattern returned
// for the same commands (no user filters). "" = None.
func TestPtDetectPatternPunctOracle(t *testing.T) {
	cases := []struct{ cmd, want string }{
		{`rg "foo|bar" src`, "search_results"},
		{"grep 'a\\|b' src", "search_results"},
		{"grep -E 'a|b' f | head", "search_results"},
		{"grep 'a|b' f|head -5", "search_results"},
		{"ls|head", "ls"},
		{"ls -la|sort|head -3", "ls"},
		{"find . -type f|head -5", "find"},
		{"find . -name 'a|b'", "find"},
		{"find . -name '*.py'|xargs wc -l", "find_raw"},
		{"git log --oneline -20|head", "git_log_basic"},
		{"git log -5 | cat", "git_log_basic"},
		{"cat f |& grep x", "search_results"},
		{"cat f|&grep x", "search_results"},
		{"echo 'a|b'", ""},
		{`echo "a|b" #c|d`, ""},
		{"echo foo#bar|baz", ""},
		{"du -sh *|sort -h|tail -3", "logs"},
		{"rg -n 'x|y' | head -20", "search_results"},
		{"git diff|head", "git_diff"},
		{"pytest -k 'a|b'", "pytest"},
		{"go test ./... | tail -5", "logs"},
		{"ps aux|grep 'x|y'", "search_results"},
		{"grep 'x|y' f ; ls|head", "search_results"},
		{"grep 'a|b' f && echo ok", "search_results"},
		{"echo 'unclosed|", ""},
		{"FOO=1 rg 'a|b' .", "search_results"},
		{"docker ps|sort", "list"},
		{"kubectl get pods|grep Running", "search_results"},
		{"ls | grep 'a|b'", "search_results"},
		{"tail -n 50 'x|y.log'", "logs"},
		{"rg 'a' | rg 'b|c'", "search_results"},
		{"rg 'a|b' >out.txt", "search_results"},
		{"rg 'a|b' 2>&1", "search_results"},
		{"cat <<'EOF'\na|b\nEOF", ""},
		{`rg "a\|b" src|head`, "search_results"},
		{"x|&y|z", ""},
		{"find . | sort|head", "find_raw"},
		{"ls 'a b|c' | head", "ls"},
		{"git log -p|head", "git_log_basic"},
		{"jq '.a|.b' f.json", "json"},
		{"echo a|&", ""},
	}
	for _, c := range cases {
		got, ok := ptDetectPattern(c.cmd)
		if !ok {
			t.Logf("%q: hands off (Python: %q)", c.cmd, c.want) // allowed, never wrong
			continue
		}
		if got != c.want {
			t.Errorf("%q: got %q, want %q", c.cmd, got, c.want)
		}
	}
}
