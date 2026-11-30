package main

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Expectations derived from visibility_rule.py, preserved_reinject.py and
// bash_compress.py (_find_preserved_lines, _find_distinctive_lines,
// _unicode_safe_head).
func TestPtVisibilityHelpers(t *testing.T) {
	re := ptVisRegex()
	if re == nil || !ptCoreRegex() || !ptErrGateRegex() {
		t.Fatal("regexps refused")
	}
	if got := ptFormatLineRanges([]int{8, 1, 2, 3, 5, 7, 2}); got != "lines 1-3, line 5, lines 7-8" {
		t.Errorf("ranges %q", got)
	}
	if ptFormatLineRange([]int{4}) != "line 4" || ptFormatLineRange([]int{9, 2}) != "lines 2-9" {
		t.Error("range")
	}
	errCases := map[string]bool{
		"ValueError: x": true, "0 errors": false, "Build failed": true, "bash: foo: command not found": true,
		"all good": false, "##[error]boom": true, "exited with code 2": true, "status=200 ok": false,
	}
	for line, want := range errCases {
		if got := ptIsErrorOrFailureLine(re, line, false, true); got != want {
			t.Errorf("is_error_or_failure_line(%q) = %v", line, got)
		}
	}
	if ptIsErrorOrFailureLine(re, `  File "x.py", line 3, in f`, false, false) {
		t.Error("stack frames excluded on request")
	}
	if ptThousands(1234567) != "1,234,567" || ptThousands(999) != "999" {
		t.Error("thousands")
	}
	if ptUnicodeSafeHead("abcé", 2) != "ab" || ptUnicodeSafeHead("aéx", 2) != "a" || ptUnicodeSafeHead("ab", 5) != "ab" {
		t.Error("unicode safe head")
	}
}

func TestPtCompressGenericExact(t *testing.T) {
	re := ptVisRegex()
	var lines []string
	for i := 1; i <= 50; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	got := ptCompressGenericExact(re, strings.Join(lines, "\n"), 20, 20)
	want := strings.Join(lines[:20], "\n") + "\n... 10 lines omitted (lines 21-30) ...\n" + strings.Join(lines[30:], "\n")
	if got != want {
		t.Errorf("generic:\n%s", got)
	}
	if got := ptCompressGenericExact(re, "a\na\na\nb", 20, 20); got != "a  (x3)\nb" {
		t.Errorf("collapse %q", got)
	}
	lines[24] = "ERROR: disk full"
	got = ptCompressGenericExact(re, strings.Join(lines, "\n"), 20, 20)
	if !strings.Contains(got, "... 9 lines omitted (lines 21-24, lines 26-30; kept 1 error/warning lines) ...\nERROR: disk full\n") {
		t.Errorf("kept error line:\n%s", got)
	}
}

func TestPtEnforceVisibility(t *testing.T) {
	re := ptVisRegex()
	var raw []string
	for i := 1; i <= 10; i++ {
		raw = append(raw, fmt.Sprintf("line %d", i))
	}
	raw[4] = "ERROR: boom"
	got := ptEnforceVisibility(re, strings.Join(raw, "\n"), "line 1", false, false)
	if got != "line 1\nERROR: boom\n... 8 lines omitted (lines 2-4, lines 6-10) ..." {
		t.Errorf("visibility %q", got)
	}
	// An existing generic marker with a drifted count is rewritten in place.
	got = ptEnforceVisibility(re, strings.Join(raw, "\n"), "line 1\n... 3 lines omitted ...\nERROR: boom", false, false)
	if got != "line 1\n... 8 lines omitted (lines 2-4, lines 6-10) ...\nERROR: boom" {
		t.Errorf("drifted marker %q", got)
	}
	if got := ptEnforceVisibility(re, "same", "same", false, false); got != "same" {
		t.Error("identity")
	}
}

func TestPtReinjectAndPreserved(t *testing.T) {
	got := ptReinject("summary", "a\nERR\nb\ntok", map[int]bool{1: true, 3: true}, map[int]bool{1: true}, false)
	if got != "summary\nERR\ntok" {
		t.Errorf("reinject %q", got)
	}
	got = ptReinject("summary", "a\nERR\nb\nt1\nt2", map[int]bool{1: true, 3: true, 4: true}, map[int]bool{1: true}, false)
	if got != "summary\nERR\nt1\n... 1 more credential-bearing lines archived in full original (retrieve via expand key) ..." {
		t.Errorf("cap %q", got)
	}
	text := "ok\ntoken ghp_" + strings.Repeat("a", 36) + "\nerror: bad\nsrc/a.py:1:error: hit"
	pres := ptFindPreservedLines(text, true)
	if !reflect.DeepEqual(pres, map[int]bool{1: true, 2: true}) {
		t.Errorf("preserved %v", pres)
	}
	var lines []string
	for i := 0; i < 10; i++ {
		lines = append(lines, "INFO request handled normally")
	}
	lines = append(lines, "INFO request handled for user-7f3a91c2")
	if got := ptFindDistinctiveLines(strings.Join(lines, "\n")); !reflect.DeepEqual(got, map[int]bool{10: true}) {
		t.Errorf("distinctive %v", got)
	}
	vis := ptVisRegex()
	pri := ptFindPriorityLines(vis, "fine\nDeprecationWarning: x\nsrc/a.py:3:error: y\nerror: z", ptErrorAndForeignPatterns(), true)
	if !reflect.DeepEqual(pri, map[int]bool{1: true, 3: true}) {
		t.Errorf("priority %v", pri)
	}
}

func TestPtEnforceBaselineSafe(t *testing.T) {
	re := ptVisRegex()
	if got := ptEnforceBaselineSafe(re, "short", "raw text", true, "P", false, 2200); got != "short" {
		t.Error("under cap")
	}
	if got := ptEnforceBaselineSafe(re, "much longer than the raw text", "raw text", true, "P", false, 2200); got != "raw text" {
		t.Error("over raw under threshold: raw")
	}
	big := strings.Repeat("x", 40_000)
	if got := ptEnforceBaselineSafe(re, big, big+"y", false, "", false, 2200); pyStrLen(got) != 2200 {
		t.Errorf("no key: head of %d", pyStrLen(got))
	}
}
