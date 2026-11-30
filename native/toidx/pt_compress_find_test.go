package main

import (
	"fmt"
	"strings"
	"testing"
)

// Expectations traced by hand through bash_compress._compress_find.

func TestPtCompressFind(t *testing.T) {
	re, gre := ptFindRegex(), ptGitRegex()
	if re == nil || gre == nil {
		t.Fatal("regexps refused")
	}
	paths := []string{".", "./README.md"}
	for i := range 30 {
		paths = append(paths, fmt.Sprintf("./src/a_%d.py", i))
	}
	paths = append(paths, "./docs/x.md", "./docs/y.md", "./node_modules/lib/index.js", "./node_modules/lib/package.json", "./node_modules/.bin/tool")
	for i := range 5 {
		paths = append(paths, fmt.Sprintf("./tests/t_%d.py", i))
	}
	out := strings.Join(paths, "\n") + "\n"
	got, ok := ptCompressFind(re, gre, out, "find . -type f")
	want := strings.Join([]string{
		"[find: 42 paths total, grouped by directory; a name ending in / has its own children listed in that directory's group." +
			" A line starting with = lists top-level paths such as the search root itself." +
			" Lines starting with * are collapsed groups (33 files collapsed in collapsed groups): they show a count, a type" +
			" breakdown and a few example names only, not every entry. The full original output is recoverable.]",
		"= .",
		"./ README.md",
		"./docs/ x.md y.md",
		"* ./src/ (30 entries: *.py x30) e.g. a_0.py a_1.py a_2.py",
		"./tests/ t_0.py t_1.py t_2.py t_3.py t_4.py",
		"* ./node_modules/ (3 paths collapsed: (no ext) x1, *.js x1, *.json x1) e.g. lib/index.js lib/package.json .bin/tool",
	}, "\n")
	if !ok || got != want {
		t.Errorf("got\n%s", got)
	}
	// A root outside the listed paths, a duplicate, and too few paths pass through.
	if got, _ := ptCompressFind(re, gre, out, "find src"); got != out {
		t.Error("paths outside the find root")
	}
	if got, _ := ptCompressFind(re, gre, "a\nb\n", "find ."); got != "a\nb\n" {
		t.Error("short")
	}
	// Names that need quoting survive the recount.
	var q []string
	for i := range 45 {
		q = append(q, fmt.Sprintf("./My Docs/it's %d.txt", i%3)+strings.Repeat("x", i))
	}
	qo := strings.Join(q, "\n")
	if got, _ := ptCompressFind(re, gre, qo, "find ."); got == qo || !strings.HasPrefix(got, "[find: 45 paths") {
		t.Errorf("quoted: %.200q", got)
	}
	if pyShlexQuote(re, "") != "''" || pyShlexQuote(re, "a/b.c") != "a/b.c" || pyShlexQuote(re, "it's") != `'it'"'"'s'` {
		t.Error("shlex.quote")
	}
}
