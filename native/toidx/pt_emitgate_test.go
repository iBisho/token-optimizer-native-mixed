package main

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Expectations derived from emit_safety_gate.classify_output / gate_or_raw.
func TestPtEmitGate(t *testing.T) {
	re := ptEmitGateRegex()
	if re == nil {
		t.Fatal("regexps refused")
	}
	var lines []string
	for i := 1; i <= 30; i++ {
		lines = append(lines, fmt.Sprintf("entry number %d with some text", i))
	}
	orig := strings.Join(lines, "\n")
	pointer := "\n\n[Full result archived (900 chars) — saved to disk, not lost.\nDo NOT re-run the original tool to get this data — read the saved copy by running this in Bash:\n    python3 /x/measure.py expand abcdef1234567890\n]"
	declared := strings.Join(lines[:5], "\n") + "\n... 25 lines omitted (lines 6-30) ..." + pointer
	if got := ptGateOrRaw(re, orig, declared, "bash_compress_pipeline", "Bash", "ls", nil, true); got != declared {
		ok, rs := ptClassifyOutput(re, orig, declared, "bash_compress_pipeline", "Bash", "ls", nil, true)
		t.Errorf("declared hiding rejected: %v %v", ok, rs)
	}
	noPointer := strings.Join(lines[:5], "\n") + "\n... 25 lines omitted (lines 6-30) ..."
	ok, rs := ptClassifyOutput(re, orig, noPointer, "bash_compress_pipeline", "Bash", "ls", nil, true)
	if ok || !reflect.DeepEqual(rs, []string{"missing_expand_cmd"}) {
		t.Errorf("no pointer: %v %v", ok, rs)
	}
	if ok, _ := ptClassifyOutput(re, orig, noPointer, "bash_compress_pipeline", "Bash", "ls", nil, false); !ok {
		t.Error("require_expand=False accepts a declared omission")
	}
	undeclared := strings.Join(lines[:5], "\n")
	ok, rs = ptClassifyOutput(re, orig, undeclared, "x", "Bash", "ls", nil, false)
	if ok || !reflect.DeepEqual(rs, []string{"missing_hidden_count", "missing_hidden_place"}) {
		t.Errorf("undeclared: %v %v", ok, rs)
	}
	crit := orig + "\nTraceback (most recent call last):\nValueError: boom"
	if got := ptGateOrRaw(re, crit, declared, "x", "Bash", "ls", nil, true); got != crit {
		t.Error("a hidden traceback must fail closed to the raw output")
	}
	if ptGateOrRaw(re, orig, orig, "x", "Bash", "ls", nil, true) != orig {
		t.Error("identity")
	}
	one := int64(2)
	ok, rs = ptClassifyOutput(re, orig, declared, "x", "Bash", "ls", &one, true)
	if ok || !reflect.DeepEqual(rs, []string{"hidden_exit_code"}) {
		t.Errorf("exit code: %v %v", ok, rs)
	}
	if !ptIsSearchContext(re, "", "Bash", "cd repo && rg x", "") || ptIsSearchContext(re, "", "Bash", "make", "") {
		t.Error("search context")
	}
}
