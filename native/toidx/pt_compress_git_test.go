package main

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
)

// Helpers and vectors from tests/test_bash_compress_git_log_find.py.
func gtSha(i int) string {
	h := sha1.Sum([]byte(fmt.Sprintf("commit-%d", i)))
	return hex.EncodeToString(h[:])
}

var gtAuthors = []string{"Ada Lovelace", "Grace Hopper", "Linus T"}

type gtOpt struct {
	subject *string
	noBody  bool
	merge   bool
	deco    string
	author  string
}

func gtCommit(i int, o gtOpt) []string {
	h := gtSha(i)
	a := o.author
	if a == "" {
		a = gtAuthors[i%3]
	}
	first := "commit " + h
	if o.deco != "" {
		first += " (" + o.deco + ")"
	}
	lines := []string{first}
	if o.merge {
		lines = append(lines, fmt.Sprintf("Merge: %s %s", h[:8], gtSha(i + 1000)[:8]))
	}
	subj := fmt.Sprintf("fix(module-%d): change behavior %d", i, i)
	if o.subject != nil {
		subj = *o.subject
	}
	lines = append(lines, fmt.Sprintf("Author: %s <%s@users.noreply.example.com>", a, strings.ToLower(strings.Fields(a)[0])),
		fmt.Sprintf("Date:   Tue Oct 13 10:%02d:00 2026 +0300", i%60), "", "    "+subj)
	if !o.noBody {
		lines = append(lines, "    ", fmt.Sprintf("    Why change %d was needed, wrapped over", i), "    two lines of prose.",
			"    ", "    Co-authored-by: Pair Person <pair@example.com>", fmt.Sprintf("    Signed-off-by: %s <x@example.com>", a))
	}
	return append(lines, "")
}

func gtGitLog(n int, noBody bool) string {
	var out []string
	for i := 0; i < n; i++ {
		o := gtOpt{merge: i%7 == 0, noBody: noBody}
		if i == 0 {
			o.deco = "HEAD -> main, tag: v1.0"
		}
		out = append(out, gtCommit(i, o)...)
	}
	return strings.Join(out, "\n")
}

func gtExpected(i int) string {
	var flags []string
	if i%7 == 0 {
		flags = append(flags, "merge")
	}
	flags = append(flags, "+2 body lines", "+2 trailers", "co-authors: Pair Person")
	deco := ""
	if i == 0 {
		deco = " (HEAD -> main, tag: v1.0)"
	}
	return fmt.Sprintf("%s 2026-10-13 10:%02d +0300 %s | fix(module-%d): change behavior %d%s [%s]",
		gtSha(i)[:10], i%60, gtAuthors[i%3], i, i, deco, strings.Join(flags, "; "))
}

func TestPtCompressGitLog(t *testing.T) {
	re := ptGitRegex()
	if re == nil {
		t.Fatal("regexps refused")
	}
	out := pySplitlines(ptCompressGitLog(re, gtGitLog(60, false)))
	if !strings.HasPrefix(out[0], "[git log: 60 commits") || len(out) != 61 {
		t.Fatalf("header %q (%d lines)", out[0], len(out))
	}
	for i := 0; i < 60; i++ {
		if out[i+1] != gtExpected(i) {
			t.Fatalf("line %d: %q want %q", i, out[i+1], gtExpected(i))
		}
	}
	var parts []string
	pipe, cjk := "fix a | b", "修复 バグ 🐛 ünïcode"
	parts = append(parts, gtCommit(1, gtOpt{subject: &pipe, noBody: true})...)
	parts = append(parts, gtCommit(2, gtOpt{subject: &cjk, author: "山田 太郎", noBody: true})...)
	w := gtCommit(3, gtOpt{noBody: true})
	w = append(w[:len(w)-1], "    continuation of the subject", "")
	parts = append(parts, w...)
	for i := 4; i <= 6; i++ {
		parts = append(parts, gtCommit(i, gtOpt{noBody: true})...)
	}
	got := pySplitlines(ptCompressGitLog(re, strings.Join(parts, "\n")))
	if got[1] != gtSha(1)[:10]+" 2026-10-13 10:01 +0300 Grace Hopper | fix a | b" ||
		got[2] != gtSha(2)[:10]+" 2026-10-13 10:02 +0300 山田 太郎 | 修复 バグ 🐛 ünïcode" ||
		!strings.HasSuffix(got[3], "| fix(module-3): change behavior 3 continuation of the subject") {
		t.Errorf("pipe/unicode/wrapped:\n%s", strings.Join(got, "\n"))
	}
	for _, raw := range []string{gtGitLog(3, false), strings.Repeat("some other text\n", 50), ""} {
		if ptCompressGitLog(re, raw) != raw {
			t.Errorf("must be untouched: %.40q", raw)
		}
	}
	amb := strings.ReplaceAll(gtGitLog(8, false), "change behavior 1", "change\x0bbehavior 1")
	if ptCompressGitLog(re, amb) != amb {
		t.Error("ambiguous separator")
	}
	// A stream cut right after the last commit line marks it truncated.
	lines := strings.Split(gtGitLog(8, false), "\n")
	last := 0
	for i, l := range lines {
		if strings.HasPrefix(l, "commit ") {
			last = i
		}
	}
	cut := pySplitlines(ptCompressGitLog(re, strings.Join(lines[:last+1], "\n")+"\n"))
	if len(cut) != 9 || !strings.HasPrefix(cut[8], gtSha(7)[:10]+" [truncated") {
		t.Errorf("truncated: %q", cut[len(cut)-1])
	}
}

func TestPtGitLogDate(t *testing.T) {
	re := ptGitRegex()
	cases := map[string]string{
		"Thu Oct 15 12:39:24 2026 +0300":  "2026-10-15 12:39 +0300",
		"Thu Oct 15 12:39:24 2026":        "2026-10-15 12:39",
		"Mon Feb 30 10:00:00 2026 +0000":  "Mon Feb 30 10:00:00 2026 +0000",
		"  garbage  ":                     "garbage",
		"Thursday October 1 1:02:03 2026": "2026-10-01 01:02",
	}
	for in, want := range cases {
		if got := ptGitLogDate(re, in); got != want {
			t.Errorf("%q: %q want %q", in, got, want)
		}
	}
}

func TestPtCompressGitStatusDiffLs(t *testing.T) {
	re, vis := ptGitRegex(), ptVisRegex()
	st := "On branch main\nYour branch is ahead of 'origin/main' by 2 commits.\n\nChanges to be committed:\n\tnew file:   a.py\n\nChanges not staged for commit:\n\tmodified:   b.py\n\tdeleted:    c.py\n\nUntracked files:\n\td.txt\n"
	if got := ptCompressGitStatus(st); got != "branch: main\nYour branch is ahead of 'origin/main' by 2 commits.\n1 staged: a.py\n2 unstaged: b.py, c.py\n1 untracked: d.txt" {
		t.Errorf("status %q", got)
	}
	if got := ptCompressGitStatus("On branch dev\nnothing to commit, working tree clean\n"); got != "branch: dev, clean" {
		t.Errorf("clean %q", got)
	}
	if got := ptCompressGitStatus("random\ntext\n"); got != "random\ntext\n" {
		t.Error("unrecognised status passes through")
	}
	var diff []string
	diff = append(diff, "diff --git a/x.py b/x.py", "--- a/x.py", "+++ b/x.py")
	for i := 0; i < 60; i++ {
		diff = append(diff, fmt.Sprintf("+added line %d", i))
	}
	got := ptCompressGitDiff(vis, re, strings.Join(diff, "\n"))
	if !strings.HasPrefix(got, strings.Join(diff[:30], "\n")+"\n\n... (33 more lines, lines 31-63, +60/-0 total)\nAll 1 changed files: x.py") {
		t.Errorf("diff:\n%s", got)
	}
	var ls []string
	for i := 0; i < 30; i++ {
		ls = append(ls, fmt.Sprintf("src/pkg/module_%02d.py", i))
	}
	ls = append(ls, "README.md")
	got = ptCompressGitLs(re, strings.Join(ls, "\n"), "git ls-files")
	if !strings.HasPrefix(got, "[git ls-files: 31 paths total, grouped by directory]\n./ README.md\nsrc/pkg/ module_00.py module_01.py") {
		t.Errorf("ls:\n%s", got)
	}
	if f := ptFeatureForCommand("git diff --stat HEAD~5", "x | 3 +++\n"); f != "cmd_git_diff_stat" {
		t.Errorf("feature %q", f)
	}
	if f := ptFeatureForCommand("git ls-files", ""); f != "cmd_git_ls" {
		t.Errorf("feature %q", f)
	}
}

func TestPtCompressBashGit(t *testing.T) {
	raw := gtGitLog(60, false)
	got, ok := ptCompressBash("git log -60", raw, nil, false, "")
	if !ok || !strings.HasPrefix(got, "[git log: 60 commits") {
		t.Fatalf("git log through compress(): %v %.80q", ok, got)
	}
	if _, ok := ptCompressBash("docker inspect web", strings.Repeat("x\n", 80), nil, false, ""); ok {
		t.Error("the docker_output pattern is not ported yet")
	}
	if got, ok := ptCompressBash("pytest -q", strings.Repeat("x\n", 80), nil, false, ""); !ok || got == "" {
		t.Error("the test runners are ported (slice 5a)")
	}
	if got, ok := ptCompressBash("git log", raw, nil, false, "fatal: x"); !ok || got != raw {
		t.Error("failure tee returns the raw output")
	}
}
