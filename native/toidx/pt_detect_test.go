package main

import "testing"

// Vectors from tests/test_bash_compress_git_log_find.py, test_command_compress_extra.py,
// test_go_cargo_node_test_compress.py and test_command_filters_toml.py (no user filters).
func TestPtDetectPattern(t *testing.T) {
	cases := map[string]string{
		"git log -60": "git_log", "git log -60 | head -20": "git_log", "git log | sort | head": "git_log",
		"git log | cut -c1-20": "git_log_basic", `git log | awk "{print $1}"`: "git_log_basic",
		"find . -type f | head -50": "find", "find . -type f | sort | tail -n 20": "find",
		"find . -type f | cut -d/ -f2 | sort | uniq -c | sort -rn": "find_raw",
		"find . -type f | xargs ls":                                "find_raw", "find . | sed s/a/b/": "find_raw", "find . | uniq -c": "find_raw",
		"git log --oneline": "git_log_basic", "git log -60p": "git_log_basic", "git log -L1,5:README.md": "git_log_basic",
		"git grep -n handle_request":                   "search_results",
		"node --test bench-check/list-options.test.js": "pytest", "node script.js": "",
		"node app.js --test": "", "node -- --test": "", `node -e "console.log(1)" --test`: "",
		"node --test tests/": "pytest", "node --experimental-strip-types --test a.test.ts": "pytest",
		"git status": "git_status", "git status -sb": "", "git status --porcelain": "", "pytest": "pytest",
		"rm -rf /": "", "find . -type f -print0": "find_raw", "npm install": "npm_install",
		"pnpm install": "pkg_install", "gh pr list": "gh_list", "gh run view 1 --log": "gh_run_log",
		"terraform plan": "terraform_plan", "docker logs x": "logs", "kubectl get pods": "k8s",
		"FOO=1 du -sh .": "disk_stats", "git ls-files": "git_ls", "git -C repo ls-tree HEAD": "git_ls",
		"cargo build": "npm_install", "go build ./...": "build", "rg TODO": "search_results",
	}
	for cmd, want := range cases {
		got, ok := ptDetectPattern(cmd)
		if !ok || got != want {
			t.Errorf("%q: got %q %v, want %q", cmd, got, ok, want)
		}
	}
	for _, cmd := range []string{"find . -type f |& head -5", "find . -type f|head -5", "find . -name 'a|b'"} {
		if _, ok := ptDetectPattern(cmd); ok {
			t.Errorf("%q: the punctuation re-tokenizing must hand off", cmd)
		}
	}
}

func TestPtBuildClassify(t *testing.T) {
	cases := map[string]bool{
		"make": true, "cargo test": true, "cargo tree": false, "npm run lint": true, "npm view x": false,
		"python -m pytest": true, "python script.py": true, "python -V": false, "node --test": true,
		"env CI=1 npm test": true, "./gradlew build": true, "npx tsc": true, "git log": false,
		"docker build .": true, "pip list": false, "": false,
	}
	for cmd, want := range cases {
		if got := ptBuildClassify(cmd); got != want {
			t.Errorf("%q: got %v want %v", cmd, got, want)
		}
	}
	shape := map[string]bool{"./build.sh": true, "run-tests": true, "deploy-prod": false, "my_lint.py": true, "echo": false}
	for cmd, want := range shape {
		if got, ok := ptShapeEligible(cmd); !ok || got != want {
			t.Errorf("shape %q: got %v %v want %v", cmd, got, ok, want)
		}
	}
}

func TestPtSplitStatementsAndCompound(t *testing.T) {
	got, ok := ptSplitStatements("cd repo && git status; echo done # note\nls")
	if !ok || len(got) != 4 || got[0] != "cd repo" || got[1] != "git status" || got[2] != "echo done" || got[3] != "ls" {
		t.Fatalf("split %q %v", got, ok)
	}
	for _, bad := range []string{"a || b", "x &", "echo $(x)", "(a)", "cat <<EOF", "'open"} {
		if _, ok := ptSplitStatements(bad); ok {
			t.Errorf("%q: want None", bad)
		}
	}
	if _, ok := ptSplitStatements("make 2>&1 && ls &>/dev/null"); !ok {
		t.Error("redirections are not background jobs")
	}
	cases := map[string]bool{
		"git status":                          false,
		"cd repo && git status":               false, // one producer
		"git status && git log":               true,
		"echo START && pytest":                false, // a literal echo label plus one producer
		"echo a; echo b":                      false, // no producer has a pattern
		"ls src; git status":                  true,
		"export X=1; set -euo pipefail; make": false,
		"a || b":                              true, // unsplittable: keep raw
	}
	for cmd, want := range cases {
		got, ok := ptUnsafeCompoundOutput(cmd)
		if !ok || got != want {
			t.Errorf("%q: got %v %v want %v", cmd, got, ok, want)
		}
	}
}
