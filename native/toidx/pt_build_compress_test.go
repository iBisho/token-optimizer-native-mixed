package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Expectations traced by hand through build_output_compress and
// command_compress_extra.compress_package_install.

func pipInstallOutput(n int) string {
	var b strings.Builder
	var names []string
	for i := range n {
		fmt.Fprintf(&b, "Collecting pkg%d==1.%d.0\n  Downloading pkg%d-1.%d.0-py3-none-any.whl (62 kB)\n", i, i, i, i)
		fmt.Fprintf(&b, "     %s 62.6/62.6 kB 1.2 MB/s eta 0:00:00\n", strings.Repeat("━", 40))
		names = append(names, fmt.Sprintf("pkg%d-1.%d.0", i, i))
	}
	b.WriteString("Installing collected packages: pkg0, pkg1\n")
	b.WriteString("Successfully installed " + strings.Join(names, " ") + "\n")
	return b.String()
}

func TestPtBuildCollapsers(t *testing.T) {
	br := ptBuildRegex()
	if br == nil {
		t.Fatal("regexps refused")
	}
	if got := ptCollapseIdenticalRuns([]string{"a", "a", "a", "b"}); strings.Join(got, "|") != "a  [3 identical lines collapsed]|b" {
		t.Errorf("identical: %q", got)
	}
	w := []string{"warning: unused `x` at a.rs:10:5", "warning: unused `x` at a.rs:20:8", "warning: unused `x` at a.rs:30:1", "done"}
	if got := ptCollapseNearIdenticalWarnings(br, w); strings.Join(got, "|") !=
		"warning: unused `x` at a.rs:10:5  [+2 near-identical warnings (2 lines collapsed in lines 2-3)]|done" {
		t.Errorf("warnings: %q", got)
	}
	tb := []string{"Traceback (most recent call last):"}
	for i := range 5 {
		tb = append(tb, fmt.Sprintf("  File \"f%d.py\", line %d, in g", i, i), "    g()")
	}
	tb = append(tb, "ValueError: x")
	want := []string{tb[0], tb[1], tb[2], tb[7], tb[8], tb[9], tb[10], "  ... [2 traceback frames dropped] ...", "ValueError: x"}
	if got := ptCollapseTracebackFrames(br, tb); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("traceback: %q", got)
	}
}

func TestPtCompressBuildPattern(t *testing.T) {
	vite := "vite v5.4.0 building for production...\ntransforming...\n✓ 120 modules transformed.\n"
	for i := range 30 {
		vite += fmt.Sprintf("dist/assets/chunk-%03d.js   %3d.5 kB\n", i, i+10)
	}
	vite += "✓ built in 2.31s\n"
	if got, ok := ptCompressBuildPattern(vite); !ok || got != "\n✓ built in 2.31s" {
		t.Errorf("vite: %q", got)
	}
	wp := strings.Repeat("asset main.js 1 KiB [emitted]\n", 18) + "ERROR in ./src/a.ts\nFound 2 errors.\nwebpack compiled with 1 error\n"
	if got, _ := ptCompressBuildPattern(wp); got != "2 error/warning lines:\nERROR in ./src/a.ts\nwebpack compiled with 1 error\n\nFound 2 errors." {
		t.Errorf("webpack: %q", got)
	}
	if got, _ := ptCompressBuildPattern("a\nb\n"); got != "a\nb\n" {
		t.Error("short")
	}
}

func TestPtCompressPackageInstall(t *testing.T) {
	br, vis, gre := ptBuildRegex(), ptVisRegex(), ptGitRegex()
	out := pipInstallOutput(10)
	want := "[package install: 31 download/progress lines collapsed (lines 1-31)]\n" + pySplitlines(out)[31]
	if got := ptCompressPackageInstall(br, vis, gre, out); got != want {
		t.Errorf("pip: %q", got)
	}
	if ptCompressPackageInstall(br, vis, gre, "a\nb\n") != "" {
		t.Error("short")
	}
	for cmd, want := range map[string]bool{"pip install requests": true, "uv pip install x": true, "pnpm install": true,
		"npm ci": true, "npm install": true, "yarn add x": true, "brew upgrade": true, "make all": false, "cargo build": false,
		"npm run build": false, "uv run pytest": false} {
		if got := ptIsPackageInstaller(cmd); got != want {
			t.Errorf("%q: installer %v", cmd, got)
		}
	}
}

func TestPtBuildInstallRun(t *testing.T) {
	snap, _ := ptSandbox(t)
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot = "" }()
	sid := "s4"
	plan := func(cmd, out string) *ptPlanned {
		payload, _ := json.Marshal(map[string]any{"tool_name": "Bash", "session_id": sid, "tool_use_id": "toolu_3",
			"tool_input":    map[string]any{"command": cmd},
			"tool_response": map[string]any{"stdout": out, "stderr": "", "interrupted": false, "isImage": false}})
		in, ok := ptParsePayload(payload)
		if !ok {
			t.Fatal("parse")
		}
		return ptPlanPostTool(in, time.Now())
	}
	if plan("mypy src", strings.Repeat("src/a.py:1: note: x\n", 40)) != nil {
		t.Error("mypy's structured compressor is not ported: python")
	}
	// The shapes of hook_equivalence.package_install_payloads.
	rep := func(n int, f func(i int) string) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(f(i))
		}
		return b.String()
	}
	for cmd, text := range map[string]string{
		"npm install": rep(30, func(i int) string {
			return fmt.Sprintf("reify:pkg%d: timing reifyNode:node_modules/pkg%d Completed in %dms\n", i, i, i)
		}) + "\nadded 812 packages, and audited 813 packages in 14s\n\nfound 0 vulnerabilities\n",
		"pnpm install": rep(30, func(i int) string {
			return fmt.Sprintf("Progress: resolved %d, reused %d, downloaded %d, added %d\n", i*10, i*9, i, i)
		}) + "Packages: +120\n" + strings.Repeat("+", 60) + "\n\ndependencies:\n+ react 18.3.1\n+ zod 3.23.8\n\nDone in 4.2s\n",
		"make all":                      rep(40, func(i int) string { return fmt.Sprintf("gcc -O2 -c src/file_%d.c -o build/file_%d.o\n", i, i) }),
		"npm run build":                 rep(40, func(i int) string { return fmt.Sprintf("vite v5.4.0 building for production... %d\n", i) }),
		"terraform apply -auto-approve": rep(40, func(i int) string { return fmt.Sprintf("aws_instance.web[%d]: Creating...\n", i) }),
		"cargo build --release": rep(40, func(i int) string { return fmt.Sprintf("   Compiling crate_%d v0.1.%d\n", i, i) }) +
			"    Finished `release` profile [optimized] target(s) in 12.31s\n",
		"vite build": "vite v5.4.0 building for production...\ntransforming...\n✓ 120 modules transformed.\n" +
			rep(30, func(i int) string {
				return fmt.Sprintf("dist/assets/chunk-%03d.js   %3d.5 kB │ gzip: %2d.1 kB\n", i, i+10, i+3)
			}) +
			"✓ built in 2.31s\n",
		"./scripts/build.sh": rep(10, func(i int) string { return fmt.Sprintf("Building module_%d\n", i) }) +
			rep(20, func(i int) string { return fmt.Sprintf("step %d done\n", i) }) + "Finished in 3s\n",
		"make -j8": rep(30, func(i int) string { return fmt.Sprintf("   Compiling dep_%d v0.1.%d\n", i, i) }) +
			rep(100, func(i int) string {
				return fmt.Sprintf("[%3d%%] Building C object CMakeFiles/app.dir/src/f_%d.c.o\n", i, i)
			}) +
			rep(4, func(i int) string {
				return fmt.Sprintf("src/f_7.c:%d:5: warning: unused variable 'x' [-Wunused-variable]\n", 12+i*10)
			}) + "[100%] Linking C executable app\n[100%] Built target app\n",
		"python scripts/train.py": rep(30, func(i int) string {
			return fmt.Sprintf(" %3d%%|%-10s| %d/100 [00:0%d<00:10]\n", i*3, strings.Repeat("█", i/3), i*3, i%10)
		}) + "Traceback (most recent call last):\n" + rep(6, func(i int) string {
			return fmt.Sprintf("  File \"/repo/lib/mod_%d.py\", line %d, in step_%d\n    step_%d()\n", i, i+10, i, i+1)
		}) + "ValueError: bad batch shape (32, 3)\n",
		"./gradlew build": strings.Repeat("Waiting for lock on build directory\n", 30) + "Build finished\n",
		"uv sync":         "Resolved 40 packages in 12ms\n" + rep(40, func(i int) string { return fmt.Sprintf(" + pkg%d==1.%d.0\n", i, i) }),
		"brew install wget": strings.Repeat("==> Downloading https://ghcr.io/v2/homebrew/core/wget/manifests/1.24.5\n"+strings.Repeat("#", 72)+" 100.0%\n", 6) +
			strings.Repeat("==> Pouring wget--1.24.5.arm64_sonoma.bottle.tar.gz\n", 10) +
			"==> Caveats\nwget is keg-only.\n\n==> Summary\n/opt/homebrew/Cellar/wget/1.24.5: 92 files, 4.5MB\n",
	} {
		p := plan(cmd, text)
		if p == nil {
			t.Errorf("%s: not native", cmd)
			continue
		}
		var o, e bytes.Buffer
		p.execute(&o, &e)
		t.Logf("%s: %d -> %d bytes", cmd, len(text), o.Len())
	}
	sid = "s3"
	p := plan("pip install -r requirements.txt", pipInstallOutput(10))
	if p == nil {
		t.Fatal("pip install not native")
	}
	var out, errb bytes.Buffer
	p.execute(&out, &errb)
	s := out.String()
	if !strings.Contains(s, "[package install: 31 download/progress lines collapsed") || !strings.Contains(s, "measure.py expand ") {
		t.Fatalf("envelope %q", s)
	}
	archives, _ := filepath.Glob(filepath.Join(snap, "tool-archive", "s3", "*.json"))
	if len(archives) != 1 {
		t.Errorf("archives %v", archives)
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	if row, err := db.queryRow("SELECT gate, reason, pattern FROM bash_coverage ORDER BY id DESC LIMIT 1"); err != nil || row == nil ||
		row[0] != "compressed" || row[1] != "build_output" || row[2] != "build_output" {
		t.Errorf("coverage %v %v", row, err)
	}
	if row, err := db.queryRow("SELECT gate FROM bash_coverage WHERE gate = 'not_read_only'"); err != nil || row == nil {
		t.Errorf("uv sync with nothing to collapse: not_read_only row %v %v", row, err)
	}
	if row, err := db.queryRow("SELECT feature, command_pattern FROM compression_events WHERE session_id = 's3'"); err != nil || row == nil ||
		row[0] != "cmd_pkg_install" || row[1] != "pip install -r requirements.txt" {
		t.Errorf("event %v %v", row, err)
	}
}
