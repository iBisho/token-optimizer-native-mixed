package main

import (
	"fmt"
	"strings"
	"testing"
)

// Expectations traced by hand through bash_compress's lint, csv, k8s and
// cloud_cli handlers.

func TestPtCompressLint(t *testing.T) {
	re := ptMiscRegex()
	if re == nil {
		t.Fatal("regexps refused")
	}
	var in []string
	var files []string
	for i, f := range []string{"a", "b", "c", "d"} {
		in = append(in, fmt.Sprintf("src/%s.py:%d:1: F401 'os' imported but unused", f, i+1))
	}
	for _, f := range []string{"e", "f", "g"} {
		in = append(in, fmt.Sprintf("src/%s.py:2:80: E501 line too long (99 > 79)", f))
	}
	in = append(in, "src/h.py:3:1: W291 trailing whitespace", "Found 8 errors.", "[*] 4 fixable with the `--fix` option.")
	for _, f := range "abcdefgh" {
		files = append(files, fmt.Sprintf("src/%c.py", f))
	}
	want := strings.Join([]string{
		"8 findings across 3 rule codes",
		"  F401 x4: src/a.py:1:1: F401 'os' imported but unused",
		"  E501 x3: src/e.py:2:80: E501 line too long (99 > 79)",
		"  W291 x1: src/h.py:3:1: W291 trailing whitespace",
		"Files with findings (>= 8, parsed from finding lines, may under-count): " + strings.Join(files, ", "),
		"",
		"Found 8 errors.",
	}, "\n")
	if got := ptCompressLint(re, strings.Join(in, "\n")); got != want {
		t.Errorf("lint:\n%s", got)
	}
	if got := ptCompressLint(re, "CVE2024 E501 x\n"); got != "CVE2024 E501 x\n" {
		t.Error("short lint")
	}
}

func TestPtCompressK8sCloudCSV(t *testing.T) {
	re, vis, gre := ptMiscRegex(), ptVisRegex(), ptGitRegex()
	k8s := "NAME READY STATUS\n"
	var names []string
	for i := range 25 {
		k8s += fmt.Sprintf("pod-%d 1/1 Running\n", i)
		if i >= 15 {
			names = append(names, fmt.Sprintf("pod-%d", i))
		}
	}
	got := ptCompressK8s(re, vis, gre, k8s)
	lines := strings.Split(got, "\n")
	if len(lines) != 17 || lines[16] != "... plus 10 more rows (25 total; names only, a name not listed has no matching resource): "+strings.Join(names, ", ") {
		t.Errorf("k8s: %q", got)
	}
	var cl []string
	for i := range 30 {
		cl = append(cl, fmt.Sprintf("item %d", i))
	}
	cl[17] = "ERROR: quota exceeded"
	want := append(append(append([]string(nil), cl[:15]...), "... 4 lines omitted (kept 1 error/warning lines) ...", cl[17]), cl[20:]...)
	if got := ptCompressCloudCLI(re, strings.Join(cl, "\n")); got != strings.Join(want, "\n") {
		t.Errorf("cloud: %q", got)
	}
	csv := "id,name\n"
	for i := range 25 {
		csv += fmt.Sprintf("%d,row %d\n", i, i)
	}
	got, ok := ptCompressCSV(csv)
	lines = strings.Split(got, "\n")
	if !ok || len(lines) != 17 || lines[0] != "id,name" || lines[16] != "... (10 more rows, 25 total)" {
		t.Errorf("csv: %q", got)
	}
	if _, ok := ptCompressCSV(strings.Replace(csv, "row 3", `"row, 3"`, 1)); ok {
		t.Error("quoted csv must hand off")
	}
	desc := "Name:         web-0\nNamespace:    default\nStatus:       Running\nAnnotations:\n"
	for i := range 10 {
		desc += fmt.Sprintf("              note/%d: v\n", i)
	}
	desc += "Environment:\n"
	for i := range 8 {
		desc += fmt.Sprintf("  VAR_%d: plain\n", i)
	}
	desc += "  DB_PASSWORD: <set to the key 'pw'>\nEvents:\n  Normal  Pulled  1m  kubelet  ok\n"
	if d := ptCompressKubectlDescribe(re, vis, gre, desc); !strings.Contains(d, "... (8 more Annotations lines collapsed, lines 7-14)") ||
		!strings.Contains(d, "DB_PASSWORD") || !strings.Contains(d, "Normal  Pulled") {
		t.Errorf("describe: %q", d)
	}
}
