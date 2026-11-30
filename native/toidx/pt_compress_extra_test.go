package main

import (
	"fmt"
	"strings"
	"testing"
)

// Expectations traced by hand through command_compress_extra.

func TestPtCompressMypyGhList(t *testing.T) {
	re, vis, gre := ptExtraRegex(), ptVisRegex(), ptGitRegex()
	if re == nil {
		t.Fatal("regexps refused")
	}
	first := `a.py:1: error: No overload variant of "f" matches argument type "int"  [call-overload]`
	in := []string{first, "a.py:1: note: Possible overload variants:"}
	for range 5 {
		in = append(in, "a.py:1: note:     def f(x: str) -> str")
	}
	var tail []string
	for i := range 8 {
		tail = append(tail, fmt.Sprintf("b.py:%d: error: Incompatible types in assignment  [assignment]", i+1))
	}
	tail = append(tail, "Found 9 errors in 2 files (checked 3 source files)")
	in = append(in, tail...)
	want := strings.Join(append([]string{first, "  ... (6 mypy overload variant notes collapsed, lines 2-7)"}, tail...), "\n")
	if got := ptCompressMypy(re, vis, gre, strings.Join(in, "\n")); got != want {
		t.Errorf("mypy:\n%s", got)
	}
	var rows, ids []string
	for i := range 25 {
		state := "OPEN"
		if i == 14 {
			state = "FAILURE"
		}
		rows = append(rows, fmt.Sprintf("%d\tFix thing %d\tfeature-%d\t%s\t2026-11-29", i, i, i, state))
		if i >= 12 && i != 14 {
			ids = append(ids, fmt.Sprint(i))
		}
	}
	want = strings.Join(append(append([]string(nil), rows[:12]...), "... [1 additional failing/flagged rows preserved] ...", rows[14],
		"... plus 12 more rows (lines 13-25 of 25 total): "+strings.Join(ids, ", ")), "\n")
	if got := ptCompressGhList(re, vis, gre, strings.Join(rows, "\n")); got != want {
		t.Errorf("gh list:\n%s", got)
	}
}

func TestPtCompressGhLogTerraform(t *testing.T) {
	re, vis, gre := ptExtraRegex(), ptVisRegex(), ptGitRegex()
	var log []string
	for i := range 20 {
		log = append(log, fmt.Sprintf("build\tSet up job\t2026-11-29T10:00:%02dZ Current runner version: 2.3%d", i, i))
	}
	log = append(log, "test\tRun pytest\t2026-11-29T10:01:00Z E   assert 1 == 2", "test\tRun pytest\t2026-11-29T10:01:01Z collected 3 items")
	for i := range 5 {
		log = append(log, fmt.Sprintf("other line %d", i))
	}
	got := ptCompressGhRunLog(re, vis, gre, strings.Join(log, "\n"))
	if !strings.HasPrefix(got, "... [20 CI setup/boilerplate lines omitted (lines 1-20)] ...\ntest\tRun pytest") ||
		!strings.Contains(got, "collected 3 items") || !strings.HasSuffix(got, "other line 4") {
		t.Errorf("gh log: %q", got)
	}
	tf := []string{"aws_instance.web: Refreshing state... [id=i-1]", "aws_s3_bucket.b: Refreshing state... [id=b]",
		"", "Terraform will perform the following actions:", "", "  # aws_instance.web will be updated in-place",
		`  ~ resource "aws_instance" "web" {`, `      ~ instance_type = "t2.micro" -> "t3.micro"`}
	for i := range 10 {
		tf = append(tf, fmt.Sprintf(`        tag_%d = "v"`, i))
	}
	tf = append(tf, `        arn = (known after apply)`, "    }", "", "Plan: 0 to add, 1 to change, 0 to destroy.")
	got = ptCompressTerraformPlan(re, vis, gre, strings.Join(tf, "\n"))
	if !strings.HasPrefix(got, "[terraform plan: 2 state-refresh/unchanged lines collapsed (lines 1-2)]") ||
		!strings.Contains(got, `-> "t3.micro"`) || !strings.Contains(got, "# ... (1 '(known after apply)', 6 unchanged attributes collapsed, lines 13-19)") ||
		!strings.HasSuffix(got, "Plan: 0 to add, 1 to change, 0 to destroy.") {
		t.Errorf("terraform:\n%s", got)
	}
}
