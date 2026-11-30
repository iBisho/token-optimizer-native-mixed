package main

import (
	"fmt"
	"strings"
	"testing"
)

// Expectations traced by hand through bash_compress._compress_pytest,
// _compress_jest and go_cargo_test_compress.

func TestPtDetectRunner(t *testing.T) {
	cases := map[string]string{"go test -v ./...": "go", "env CGO_ENABLED=0 go test ./x": "go",
		"/usr/bin/cargo test --all": "cargo", "node --test": "node", "node --inspect --test x.js": "node",
		"node x.js --test": "", "node -- --test": "", "go build ./...": "", "cargo test | tail -n 5": "cargo",
		"'unterminated": "", "FOO=1": ""}
	for cmd, want := range cases {
		if got := ptDetectRunner(cmd); got != want {
			t.Errorf("%q: %q want %q", cmd, got, want)
		}
	}
}

func rlines(n int, f func(i int) string) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(f(i))
	}
	return b.String()
}

func TestPtCompressGoCargoNode(t *testing.T) {
	re := ptRunnerRegex()
	if re == nil {
		t.Fatal("regexps refused")
	}
	goOut := rlines(20, func(i int) string {
		s := fmt.Sprintf("=== RUN   TestCase%d\n", i)
		if i == 3 {
			s += "    case_test.go:12: some log\n        continuation\n"
		}
		return s + fmt.Sprintf("--- PASS: TestCase%d (0.00s)\n", i)
	}) + "PASS\nok  \texample.com/pkg\t0.120s\n"
	if got, want := ptCompressGoTest(re, goOut), "go test: 20 passed\n\nok  \texample.com/pkg\t0.120s"; got != want {
		t.Errorf("go: %q", got)
	}
	goFail := rlines(16, func(i int) string {
		return fmt.Sprintf("=== RUN   TestCase%d\n--- PASS: TestCase%d (0.00s)\n", i, i)
	}) + "=== RUN   TestBad\n    bad_test.go:9: got 1 want 2\n--- FAIL: TestBad (0.00s)\nFAIL\nFAIL\texample.com/pkg\t0.2s\n"
	if got, want := ptCompressGoTest(re, goFail), "go test: 16 passed, 1 failed\n\n    bad_test.go:9: got 1 want 2\n--- FAIL: TestBad (0.00s)\n\nFAIL\texample.com/pkg\t0.2s"; got != want {
		t.Errorf("go fail: %q", got)
	}
	cargo := "     Running unittests src/lib.rs (target/debug/deps/x-abc)\n\nrunning 20 tests\n" +
		rlines(20, func(i int) string { return fmt.Sprintf("test tests::t_%d ... ok\n", i) }) +
		"\ntest result: ok. 20 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.01s\n"
	if got, want := ptCompressCargoTest(re, cargo), "cargo test: 20 ok\n\n[Running unittests src/lib.rs (target/debug/deps/x-abc)] test result: ok. 20 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.01s"; got != want {
		t.Errorf("cargo: %q", got)
	}
	node := "TAP version 13\n" + rlines(16, func(i int) string {
		return fmt.Sprintf("# Subtest: t %d\nok %d - t %d\n  ---\n  duration_ms: 0.5\n  ...\n", i, i+1, i)
	}) + "1..16\n# tests 16\n# pass 16\n# fail 0\n"
	if got, want := ptCompressNodeTest(re, node), "# tests 16\n# pass 16\n# fail 0"; got != want {
		t.Errorf("node: %q", got)
	}
	if ptCompressForCommand(re, goOut, "pytest") != "" || ptCompressForCommand(re, cargo, "go test") != "" {
		t.Error("runner mismatch must give None")
	}
	if ptCompressGoTest(re, "=== RUN x\n") != "" {
		t.Error("short go output")
	}
}

func TestPtCompressPytestJest(t *testing.T) {
	re := ptRunnerRegex()
	head := "============================= test session starts ==============================\n" +
		"platform linux -- Python 3.12.0, pytest-8.0.0\nrootdir: /repo\ncollected 300 items\n\n"
	pass := head + rlines(12, func(i int) string {
		return fmt.Sprintf("tests/test_mod_%d.py %s [%3d%%]\n", i, strings.Repeat(".", 25), (i+1)*8)
	}) +
		"\n============================= 300 passed in 4.20s ==============================\n"
	if got := ptCompressPytest(re, pass, "pytest"); got != "300 passed in 4.20s ==============================" {
		t.Errorf("pass: %q", got)
	}
	fail := head + rlines(8, func(i int) string { return fmt.Sprintf("tests/test_mod_%d.py ....\n", i) }) +
		"=================================== FAILURES ===================================\n" +
		"___ test_a ___\n    def test_a():\n>       assert 1 == 2\nE       assert 1 == 2\n\ntests/test_a.py:3: AssertionError\n" +
		"=========================== short test summary info ============================\n" +
		"FAILED tests/test_a.py::test_a - assert 1 == 2\n" +
		"========================= 1 failed, 19 passed in 0.10s =========================\n"
	want := "tests/test_a.py:3: AssertionError\nFAILED tests/test_a.py::test_a - assert 1 == 2\n1 failed, 19 passed in 0.10s =========================" +
		"\n\n___ test_a ___\n    def test_a():\n>       assert 1 == 2\nE       assert 1 == 2\n\ntests/test_a.py:3: AssertionError"
	if got := ptCompressPytest(re, fail, "pytest"); got != want {
		t.Errorf("fail: %q", got)
	}
	short := "a\nb\n"
	if ptCompressPytest(re, short, "pytest") != short {
		t.Error("short")
	}
	noSummary := rlines(20, func(i int) string { return fmt.Sprintf("line %d\n", i) })
	if ptCompressPytest(re, noSummary, "pytest") != noSummary {
		t.Error("no summary")
	}
	jest := rlines(5, func(i int) string { return fmt.Sprintf("PASS src/a%d.test.js\n", i) }) +
		"FAIL src/b.test.js > suite > case\n    Expected: 1\n    Received: 2\n" +
		"Test Suites: 1 failed, 5 passed, 6 total\nTests:       1 failed, 30 passed, 31 total\nTime:        2.3 s\n"
	if got, want := ptCompressJest(jest), "Test Suites: 1 failed, 5 passed, 6 total\nTests:       1 failed, 30 passed, 31 total\nTime:        2.3 s\n\nFailures:\nFAIL src/b.test.js > suite > case\nExpected: 1\nReceived: 2"; got != want {
		t.Errorf("jest: %q", got)
	}
	if ptCompressJest("nothing here\n") != "nothing here\n" {
		t.Error("jest fallback")
	}
}
