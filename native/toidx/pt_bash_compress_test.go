package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPtShellPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		cases := map[string]string{`C:\a\measure.py`: "C:/a/measure.py", `C:\First Last\m.py`: `"C:/First Last/m.py"`,
			`C:\50%\m.py`: `'C:/50%/m.py'`}
		for in, want := range cases {
			if got := ptShellPath(in); got != want {
				t.Errorf("%q: %q want %q", in, got, want)
			}
		}
		return
	}
	cases := map[string]string{"/a/measure.py": "/a/measure.py", "/a b/m.py": "'/a b/m.py'", `/it's/m.py`: `"/it's/m.py"`}
	for in, want := range cases {
		if got := ptShellPath(in); got != want {
			t.Errorf("%q: %q want %q", in, got, want)
		}
	}
}

func TestPtBashCompressRun(t *testing.T) {
	snap, _ := ptSandbox(t)
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot = "" }()
	raw := gtGitLog(60, false)
	payload, _ := json.Marshal(map[string]any{"tool_name": "Bash", "session_id": "s1", "tool_use_id": "toolu_1",
		"tool_input":    map[string]any{"command": "git log -60"},
		"tool_response": map[string]any{"stdout": raw, "stderr": "", "interrupted": false, "isImage": false}})
	in, ok := ptParsePayload(payload)
	if !ok {
		t.Fatal("parse")
	}
	p := ptPlanPostTool(in, time.Now())
	if p == nil {
		t.Fatal("git log compression not native")
	}
	var out, errb bytes.Buffer
	p.execute(&out, &errb)
	s := out.String()
	if !strings.HasPrefix(s, `{"hookSpecificOutput": {"hookEventName": "PostToolUse", "updatedToolOutput": {"stdout": "[git log: 60 commits`) ||
		!strings.Contains(s, "measure.py expand ") || !strings.HasSuffix(s, "\"interrupted\": false, \"isImage\": false}}}\n") {
		t.Fatalf("envelope %.300q ... %q", s, s[max(0, len(s)-120):])
	}
	archives, _ := filepath.Glob(filepath.Join(snap, "tool-archive", "s1", "*.json"))
	if len(archives) != 2 { // the compress_with_preservation original and archive_result's copy
		t.Errorf("archives %v", archives)
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	row, err := db.queryRow("SELECT gate, reason, pattern FROM bash_coverage")
	if err != nil || row == nil || row[0] != "compressed" || row[1] != "read_only" || row[2] != "git_log" {
		t.Errorf("coverage %v %v", row, err)
	}
	row, err = db.queryRow("SELECT feature, command_pattern, tier, verified, session_id FROM compression_events")
	if err != nil || row == nil || row[0] != "bash_compress_pipeline" || row[1] != "git log -60" || row[2] != "measured" || row[3] != int64(1) || row[4] != "s1" {
		t.Errorf("compression event %v %v", row, err)
	}
	if _, err := os.Stat(filepath.Join(snap, "tool-archive", ".locks", "s1.lease")); err != nil {
		t.Error("session lease")
	}
}

// A helped compression whose baseline/emit gate fell back to raw stdout still
// archived the original (archive_original runs before those gates).
func TestPtBashCompressGateFallbackArchives(t *testing.T) {
	snap, _ := ptSandbox(t)
	j := &ptCompressJob{helped: true, pattern: "git_log", sid: "s2", key: "0123456789abcdef", cleaned: "x"}
	r := &ptRun{snap: snap}
	if out := j.run(r, strings.Repeat("raw line\n", 20), "", "", "s2"); out != "" {
		t.Fatalf("envelope %q", out)
	}
	if _, err := os.Stat(filepath.Join(snap, "tool-archive", "s2", "0123456789abcdef.json")); err != nil {
		t.Error("original not archived")
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	if row, err := db.queryRow("SELECT gate, reason, pattern FROM bash_coverage"); err != nil || row == nil || row[0] != "under_10pct" || row[2] != "git_log" {
		t.Errorf("coverage %v %v", row, err)
	}
}

// The git scenarios of hook_equivalence.git_compress_outputs (same shapes)
// must plan natively and run; a non-git compressor still hands off.
func TestPtGitCompressScenarios(t *testing.T) {
	ptSandbox(t)
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot = "" }()
	var b strings.Builder
	rep := func(n int, f func(i int) string) string {
		b.Reset()
		for i := range n {
			b.WriteString(f(i))
		}
		return b.String()
	}
	diff := rep(12, func(f int) string {
		s := fmt.Sprintf("diff --git a/src/mod_%d.py b/src/mod_%d.py\nindex %07x..%07x 100644\n--- a/src/mod_%d.py\n+++ b/src/mod_%d.py\n@@ -1,18 +1,18 @@\n", f, f, f, f+1, f, f)
		for k := range 6 {
			s += fmt.Sprintf(" context line %d\n-old value %d\n+new value %d\n", k, k, k)
		}
		return s
	})
	status := "On branch main\nYour branch is up to date with 'origin/main'.\n\nChanges to be committed:\n  (use \"git restore --staged <file>...\" to unstage)\n" +
		rep(15, func(i int) string { return fmt.Sprintf("\tmodified:   src/staged_%d.py\n", i) }) +
		"\nChanges not staged for commit:\n  (use \"git add <file>...\" to update what will be committed)\n  (use \"git restore <file>...\" to discard changes in working directory)\n" +
		rep(25, func(i int) string { return fmt.Sprintf("\tmodified:   src/unstaged_%d.py\n", i) }) +
		"\nUntracked files:\n  (use \"git add <file>...\" to include in what will be committed)\n" +
		rep(20, func(i int) string { return fmt.Sprintf("\tnotes/draft_%d.md\n", i) }) +
		"\nno changes added to commit (use \"git add\" and/or \"git commit -a\")\n"
	cases := []struct {
		cmd, out string
		native   bool
	}{
		{"git log -60", rep(60, func(i int) string {
			return fmt.Sprintf("commit %040x\nAuthor: Dev %d <dev%d@example.com>\nDate:   Mon Nov %d 10:%02d:00 2026 +0100\n\n    Change number %d: adjust module %d\n\n", i*7919, i%3, i%3, i%28+1, i%60, i, i%9)
		}), true},
		{"git log --oneline -80", rep(80, func(i int) string { return fmt.Sprintf("%07x Change number %d\n", i*7919, i) }), true},
		{"git diff", diff, true},
		{"git diff --stat", rep(30, func(i int) string {
			return fmt.Sprintf(" src/pkg/module_%02d.py | %3d %s%s\n", i, i*3+1, strings.Repeat("+", i%20+1), strings.Repeat("-", i%5))
		}) + " 30 files changed, 480 insertions(+), 60 deletions(-)\n", true},
		{"git ls-files", rep(300, func(i int) string { return fmt.Sprintf("src/pkg_%d/module_%03d.py\n", i%12, i) }), true},
		{"git status", status, true},
		{"git status", rep(40, func(i int) string { return fmt.Sprintf("\tmodified:   src/file_%d.py\n", i) }), true},
		{"pytest -q", strings.Repeat(".", 150) + "\n150 passed in 1.2s\n", true},
		{"pytest", "platform linux -- Python 3.12.0, pytest-8.0.0\nrootdir: /repo\ncollected 300 items\n\n" +
			rep(12, func(i int) string {
				return fmt.Sprintf("tests/test_mod_%d.py %s [%3d%%]\n", i, strings.Repeat(".", 25), (i+1)*8)
			}) +
			"\n============================= 300 passed in 4.20s ==============================\n", true},
		{"go test -v ./...", rep(30, func(i int) string {
			return fmt.Sprintf("=== RUN   TestCase%d\n--- PASS: TestCase%d (0.00s)\n", i, i)
		}) + "PASS\nok  \texample.com/pkg\t0.120s\n", true},
		{"cargo test", "     Running unittests src/lib.rs (target/debug/deps/x-abc)\n\nrunning 30 tests\n" +
			rep(30, func(i int) string { return fmt.Sprintf("test tests::t_%d ... ok\n", i) }) +
			"\ntest result: ok. 30 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.01s\n", true},
		{"node --test", "TAP version 13\n" + rep(20, func(i int) string {
			return fmt.Sprintf("# Subtest: t %d\nok %d - t %d\n  ---\n  duration_ms: 0.5\n  ...\n", i, i+1, i)
		}) + "1..20\n# tests 20\n# pass 20\n# fail 0\n", true}, // not read-only: the build output branch (5c)
		{"npx jest", rep(30, func(i int) string { return fmt.Sprintf("PASS src/a%d.test.js (%d ms)\n", i, i*7) }) +
			"\nTest Suites: 30 passed, 30 total\nTests:       120 passed, 120 total\nTime:        2.3 s\n", true},
		{"npm test", rep(30, func(i int) string { return fmt.Sprintf("  ✓ case %d (%dms)\n", i, i) }) +
			"\n  30 passing (120ms)\n", true},
		{"python -m pytest tests", "collected 300 items\n\n" + rep(8, func(i int) string { return fmt.Sprintf("tests/test_mod_%d.py ....\n", i) }) +
			"=================================== FAILURES ===================================\n" +
			"___ test_a ___\n    def test_a():\n>       assert 1 == 2\nE       assert 1 == 2\n\ntests/test_a.py:3: AssertionError\n" +
			"FAILED tests/test_a.py::test_a - assert 1 == 2\n========================= 1 failed, 19 passed in 0.10s =========================\n", true},
		{"echo START && pytest -q", "START\n" + strings.Repeat(".", 150) + "\n150 passed in 1.2s\n", true}, // no pattern: compress() returns it as is (under 2000 chars)
		{"grep -rn compute src", rep(120, func(i int) string {
			return fmt.Sprintf("src/pkg_%d/mod.py:%d:    value = compute(arg_%d)\n", i/4, (i%4)*7+1, i%4)
		}), true},
		{"rg -n \"import x\" .", rep(10, func(i int) string { return fmt.Sprintf("src/app_%d.js:%d:import x from 'lib'\n", i, i+1) }) +
			rep(25, func(i int) string {
				return fmt.Sprintf("node_modules/lib_%d/index.js:%d:import x from 'lib'\n", i, i+3)
			}) +
			rep(5, func(i int) string { return fmt.Sprintf("dist/bundle_%d.min.js:1:import x from 'lib'\n", i) }) +
			"package-lock.json:120:    \"lib\": \"1.0.0\"\nweb/yarn.lock:40:lib@1.0.0\nBinary file assets/logo.png matches\n" +
			rep(3, func(i int) string { return fmt.Sprintf("rg: dir_%d: Permission denied (os error 13)\n", i) }), true},
		{"ps aux", "USER  PID %CPU %MEM COMMAND\n" + rep(80, func(i int) string {
			return fmt.Sprintf("dev  %5d  0.%d  1.%d /usr/bin/worker --id %d --queue jobs-%d\n", 1000+i, i%10, i%7, i, i%5)
		}), true},
		{"git stash show -p", "Starting job\nException in thread \"main\" java.lang.IllegalStateException: boom\n" +
			rep(40, func(i int) string { return fmt.Sprintf("\tat com.example.mod%d.Svc.run(Svc.java:%d)\n", i, i+10) }) +
			"Caused by: java.io.IOException: disk\n" +
			rep(10, func(i int) string { return fmt.Sprintf("\tat com.example.io%d.Disk.write(Disk.java:%d)\n", i, i+3) }), true},
		{"ls -la src", rep(60, func(i int) string {
			return fmt.Sprintf("-rw-r--r--  1 dev staff  %5d Nov 29 10:00 module_%03d.py\n", i*97, i)
		}), true},
		{"pip list", "Package    Version\n---------- -------\n" + rep(40, func(i int) string { return fmt.Sprintf("pkg%-7d 1.%d.0\n", i, i) }), true},
		{"tree src", "src\n" + rep(30, func(i int) string {
			return fmt.Sprintf("├── d%d\n│   └── e%d\n│       └── deep_%d.py\n", i, i, i)
		}) + "\n60 directories, 30 files\n", true},
		{"docker ps", "CONTAINER ID   IMAGE          COMMAND   STATUS   NAMES\n" + rep(30, func(i int) string {
			return fmt.Sprintf("%012x   app:%d   \"run\"     Up       svc_%d\n", i, i, i)
		}), true},
		{"npm ls", "app@1.0.0 /repo\n" + rep(30, func(i int) string { return fmt.Sprintf("├── dep-%d@1.%d.0\n", i, i) }) + "└── last@2.0.0\n", true},
		{"journalctl -u app --no-pager", strings.Repeat("Nov 29 10:00:01 host app[42]: heartbeat ok\n", 30) +
			rep(10, func(i int) string { return fmt.Sprintf("Nov 29 10:01:%02d host app[42]: request %d served\n", i, i) }), true},
		{"sqlite3 app.db 'select id, name from t'", "id|name\n--|----\n" + rep(60, func(i int) string { return fmt.Sprintf("%d|row %d\n", i, i) }), true},
		{"du -sh *", rep(30, func(i int) string { return fmt.Sprintf("%dK\tdir_%d\n", i*4, i) }), true},
		{"find . -type f", rep(60, func(i int) string { return fmt.Sprintf("./src/pkg_%d/mod_%d.py\n", i%6, i) }), true},
		{"find . -name 'test_*.py'", rep(60, func(i int) string { return fmt.Sprintf("./pkg_%d/sub/test_%d.py\n", i%4, i) }), true},
		{"find . -type f", rep(45, func(i int) string { return fmt.Sprintf("./My Docs/it's report %d.txt\n", i) }), true},
		{"find /srv/app -type f", rep(50, func(i int) string { return fmt.Sprintf("/srv/app/d%d/file_%d.conf\n", i/25, i) }), true},
		{"find node_modules/lib -type f", rep(45, func(i int) string { return fmt.Sprintf("node_modules/lib/dist/f_%d.js\n", i) }), true},
		{"find . -type f -print0", rep(60, func(i int) string { return fmt.Sprintf("./pkg_%d/sub/test_%d.py\x00", i%4, i) }), true},
		{"kubectl get pods", "NAME READY STATUS\n" + rep(30, func(i int) string { return fmt.Sprintf("pod-%d 1/1 Running\n", i) }), true},
		{"ruff check src", rep(30, func(i int) string {
			return fmt.Sprintf("src/m%d.py:%d:1: F401 `os` imported but unused\n", i, i+1)
		}) + "Found 30 issues.\n", true},
		{"eslint src", rep(30, func(i int) string {
			return fmt.Sprintf("src/m%d.js\n  %d:5  warn  Unexpected console statement  no-console\n", i, i+1)
		}), true},
		{"kubectl describe pod web-0", "Name:         web-0\nNamespace:    default\nStatus:       Running\nAnnotations:\n" +
			rep(20, func(i int) string { return fmt.Sprintf("              note/%d: v\n", i) }) +
			"Events:\n  Normal  Pulled  1m  kubelet  ok\n", true},
		{"gcloud compute instances list", rep(40, func(i int) string {
			return fmt.Sprintf("vm-%d  us-central1-a  e2-small  10.0.0.%d  RUNNING\n", i, i)
		}), true},
		{"aws s3 ls s3://bucket", rep(40, func(i int) string {
			return fmt.Sprintf("2026-11-29 10:00:%02d       %d obj_%d.json\n", i, i*100, i)
		}), true},
		{"csvcut -c 1,2 data.csv", "id,name\n" + rep(30, func(i int) string { return fmt.Sprintf("%d,row %d\n", i, i) }), true},
		{"docker inspect web", "[\n" + rep(40, func(i int) string { return fmt.Sprintf("  {\"Id\": \"%d\", \"Name\": \"web-%d\"},\n", i, i) }) + "  {}\n]\n", true},
		{"docker inspect web", `[{"Id": "a", "Id": "b", "N": NaN, "I": -Infinity, "Z": -0, "E": 1E400, "F": 2.50, "R": "na` + "ï" +
			`ve", "Nested": {"k": [1, {"x": null}]}}` + strings.Repeat(`, {"Id": "c"}`, 30) + "]", true},
		{"docker exec web journalctl -u app --no-pager", strings.Repeat("2026-11-29 container started\n", 30) + "ready\n", true},
		{"docker inspect web", `[{"s": "` + `\` + `ud800"}` + strings.Repeat(`, {"s": "x"}`, 40) + "]", false}, // a lone surrogate
		{"mypy src", rep(40, func(i int) string { return fmt.Sprintf("src/a.py:%d: note: Revealed type is \"builtins.int\"\n", i) }), true},
		{"gh run view 123 --log", rep(20, func(i int) string {
			return fmt.Sprintf("build\tSet up job\t2026-11-29T10:00:%02dZ Current runner version: 2.3%d\n", i, i)
		}) + "test\tRun pytest\t2026-11-29T10:01:00Z E   assert 1 == 2\n" + rep(5, func(i int) string { return fmt.Sprintf("other line %d\n", i) }), true},
		{"gh pr list --limit 40", rep(40, func(i int) string { return fmt.Sprintf("%d\tFix thing %d\tfeature-%d\tOPEN\t2026-11-29\n", i, i, i) }), true},
		{"terraform plan", rep(10, func(i int) string { return fmt.Sprintf("aws_instance.web_%d: Refreshing state... [id=i-%d]\n", i, i) }) +
			"\nTerraform will perform the following actions:\n\n  # aws_instance.web will be updated in-place\n" +
			"  ~ resource \"aws_instance\" \"web\" {\n      ~ instance_type = \"t2.micro\" -> \"t3.micro\"\n" +
			rep(12, func(i int) string { return fmt.Sprintf("        tag_%d = \"v\"\n", i) }) +
			"    }\n\nPlan: 0 to add, 1 to change, 0 to destroy.\n", true},
		{"tofu plan -no-color", rep(10, func(i int) string { return fmt.Sprintf("aws_instance.web_%d: Refreshing state... [id=i-%d]\n", i, i) }) +
			"\nOpenTofu will perform the following actions:\n" + rep(15, func(i int) string { return fmt.Sprintf("  + tag_%d = \"v\"\n", i) }) +
			"Plan: 1 to add, 0 to change, 0 to destroy.\n", true},
		{"cat src/a.py", rep(40, func(i int) string { return fmt.Sprintf("line %d\n", i) }), true},
		{"cd /repo && rg -n line src", rep(40, func(i int) string { return fmt.Sprintf("src/a.py:%d:line %d\n", i, i) }), false}, // eligible-effective is not ported yet
	}
	for _, c := range cases {
		payload, _ := json.Marshal(map[string]any{"tool_name": "Bash", "session_id": "eq-sess", "tool_use_id": "toolu_eq_1",
			"tool_input":    map[string]any{"command": c.cmd},
			"tool_response": map[string]any{"stdout": c.out, "stderr": "", "interrupted": false, "isImage": false}})
		in, ok := ptParsePayload(payload)
		if !ok {
			t.Fatal("parse")
		}
		p := ptPlanPostTool(in, time.Now())
		if (p != nil) != c.native {
			t.Errorf("%s (%d chars): native %v want %v", c.cmd, len(c.out), p != nil, c.native)
			continue
		}
		if p != nil {
			var out, errb bytes.Buffer
			p.execute(&out, &errb)
			t.Logf("%s: %d -> %d bytes of stdout", c.cmd, len(c.out), out.Len())
		}
	}
}
