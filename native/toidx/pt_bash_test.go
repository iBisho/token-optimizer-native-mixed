package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestPtShlexSplit(t *testing.T) {
	got, err := ptShlexSplit(`a 'b c' "d\"e" f\ g "x\y" ''`)
	want := []string{"a", "b c", `d"e`, "f g", `x\y`, ""}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q %v want %q", got, err, want)
	}
	for _, bad := range []string{`"unclosed`, `x\`, `'a`} {
		if _, err := ptShlexSplit(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestPtEndsWithTruncatingFilter(t *testing.T) {
	cases := map[string]bool{
		"cat log | tail -5": true, "grep -c foo f": true, "grep -A3 foo f": false, "ls | wc -l": true,
		"echo 'a|b'": false, "/usr/bin/head -n 3 x": true, "grep --count foo": false, "ls": false, "": false,
	}
	for cmd, want := range cases {
		if got := ptEndsWithTruncatingFilter(cmd); got != want {
			t.Errorf("%q: got %v want %v", cmd, got, want)
		}
	}
}

func TestPtHeredocs(t *testing.T) {
	re := ptThrashRegex()
	if re == nil {
		t.Fatal("thrash regexps refused")
	}
	cmd := "cat <<EOF > f.c\nint x;\nEOF\necho hi"
	if got := ptNormalizeCommand(re, cmd); got != "cat <<EOF > f.cecho hi" {
		t.Errorf("normalize: %q", got)
	}
	hds := ptFindHeredocs(re, cmd)
	if len(hds) != 1 || hds[0].body != "int x;" || hds[0].opener != "<<EOF > f.c" {
		t.Errorf("heredocs: %+v", hds)
	}
	if got := ptNormalizeCommand(re, "  ls -la \n"); got != "ls -la" {
		t.Errorf("plain: %q", got)
	}
	if len(ptFindHeredocs(re, "cat <<EOF\nnever closed")) != 0 {
		t.Error("unclosed heredoc")
	}
}

func TestPtSmallHelpers(t *testing.T) {
	if ptSanitizeLabel("a`b\nc\rd") != "a'b c d" {
		t.Error("label")
	}
	if ptDedupStoreID("s", ptMainAgentSentinel) != "s" || ptDedupStoreID("s", "  ") != "s" {
		t.Error("main agent")
	}
	if got := ptDedupStoreID("s", "agent-A"); !strings.HasPrefix(got, "s-agent-") || len(got) != len("s-agent-")+16 {
		t.Errorf("agent store %q", got)
	}
	if ptEstimateTokens("") != 0 || ptEstimateTokens("abcd") != 2 || ptEstimateTokens("日本") != 2 || ptEstimateTokens("é") != 1 {
		t.Error("estimate_tokens")
	}
	if !ptIsUUID("0123abcd-0000-4000-8000-ABCDEF012345") || ptIsUUID("x") {
		t.Error("uuid")
	}
	if ok, nz := ptASCIIDigits("007"); !ok || !nz {
		t.Error("digits")
	}
	if ok, nz := ptASCIIDigits("000"); !ok || nz {
		t.Error("zero digits")
	}
}

func TestPtLooksLikeFailure(t *testing.T) {
	re := ptThrashRegex()
	code := int64(0)
	cases := []struct {
		out, errS string
		exit      *int64
		nz, redir bool
		want      bool
	}{
		{"Error: 0.00083", "", nil, false, true, false},
		{"", "main.c:3: error: x", nil, false, false, true},
		{"Traceback (most recent", "", nil, false, false, false},
		{"Traceback (most recent", "", nil, false, true, true},
		{"anything", "error: x", &code, false, false, false},
	}
	for _, c := range cases {
		got, ok := ptLooksLikeFailure(re, c.out, c.errS, c.exit, c.nz, c.redir)
		if !ok || got != c.want {
			t.Errorf("%+v: got %v %v", c, got, ok)
		}
	}
}

func TestPtThrashStreak(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("TOKEN_OPTIMIZER_REDACT_PATTERNS_FILE", "")
	snap := t.TempDir()
	var nudges []string
	for i := 0; i < 3; i++ {
		job, ok := ptThrashPlan("ls", "a\nb", "", nil, false, "", "sess1")
		if !ok || job == nil {
			t.Fatalf("plan %d: %v %v", i, job, ok)
		}
		nudges = append(nudges, job.run(&ptRun{snap: snap}))
	}
	if nudges[0] != "" || nudges[1] != "" || !strings.HasPrefix(nudges[2], "[Token Optimizer: `ls` has run 3 times this session") {
		t.Fatalf("nudges %q", nudges)
	}
	if job, ok := ptThrashPlan("ls", "a", "", nil, false, "", "sess1"); !ok || job != nil {
		t.Fatal("one-char output is not recorded")
	}
	if _, ok := ptThrashPlan("ls", "ab", "", nil, false, "", "sess1\n"); ok {
		t.Fatal("a trailing-newline session id must hand off")
	}
}
