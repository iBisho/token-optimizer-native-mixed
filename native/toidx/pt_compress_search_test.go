package main

import (
	"strings"
	"testing"
)

// Expectations traced by hand through bash_search_results.render_search_results
// and bash_compress._compress_stack_trace.

func TestPtRenderSearchResults(t *testing.T) {
	re, vis := ptSearchRegex(), ptVisRegex()
	if re == nil || vis == nil {
		t.Fatal("regexps refused")
	}
	files := []ptSearchFile{
		{"src/a.py", []string{"src/a.py:1:foo", "src/a.py:2:foo", "src/a.py:3:foo", "src/a.py:4:foo", "src/a.py:5:foo"}},
		{"node_modules/x/i.js", []string{"node_modules/x/i.js:1:foo", "node_modules/x/i.js:9:foo"}},
		{"yarn.lock", []string{"yarn.lock:3:foo"}},
		{"web/b.min.js", []string{"web/b.min.js:1:foo"}},
	}
	got, ok := ptRenderSearchResults(re, vis, files, []string{"Binary file z matches", "plain"}, "rg foo")
	want := strings.Join([]string{
		"[Search results: 9 matches across 4 files. ALL matching filenames listed; up to 3 matches per file shown for the first 20 files. Other match content omitted.]",
		"src/a.py:1:foo", "src/a.py:2:foo", "src/a.py:3:foo",
		"  ... 2 more matches in src/a.py (lines 4-5) ...",
		"",
		"[Folded noisy matches: 4 matches collapsed across 3 files in 3 folder(s) (not explicitly targeted):]",
		"  node_modules/: 2 matches across 1 file",
		"  ./ (lockfiles: yarn.lock): 1 match across 1 file",
		"  web/ (*.min.js): 1 match across 1 file",
		"",
		"Binary file z matches",
		"plain",
	}, "\n")
	if !ok || got != want {
		t.Errorf("got\n%s", got)
	}
	// Targeting node_modules keeps its matches.
	got, _ = ptRenderSearchResults(re, vis, files[1:2], nil, "rg foo node_modules/")
	if strings.Contains(got, "Folded") || !strings.Contains(got, "node_modules/x/i.js:9:foo") {
		t.Errorf("targeted: %q", got)
	}
	folders, locks, minified := ptExplicitlyTargeted(re, "rg --glob=dist/** x pnpm-lock.yaml app.min.js")
	if !folders["dist"] || !locks || !minified {
		t.Errorf("targeted flags %v %v %v", folders, locks, minified)
	}
}

func TestPtCompressStackTrace(t *testing.T) {
	re := ptSearchRegex()
	var b strings.Builder
	b.WriteString("Starting job\nException in thread \"main\" java.lang.IllegalStateException: boom\n")
	for i := range 30 {
		b.WriteString("\tat com.example.Svc.run" + strings.Repeat("x", i%3) + "(Svc.java:10)\n")
	}
	got := ptCompressStackTrace(re, b.String())
	lines := strings.Split(got, "\n")
	if len(lines) != 23 || lines[0] != "Starting job" || lines[22] != "... (10 stack frames omitted)" {
		t.Errorf("trace: %q", got)
	}
	if !ptLooksLikeStackTrace(re, b.String()) || ptLooksLikeStackTrace(re, "a\nb\n") {
		t.Error("looks like")
	}
}
