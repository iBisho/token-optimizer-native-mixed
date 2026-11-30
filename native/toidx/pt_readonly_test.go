package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestPtShlexOpts(t *testing.T) {
	cases := []struct {
		in       string
		comments bool
		punct    string
		want     []string
	}{
		{`a b#c d`, true, "", []string{"a", "b"}},
		{`a 'b#c' d`, true, "", []string{"a", "b#c", "d"}},
		{`a #x`, false, "", []string{"a", "#x"}},
		{`git log|head -5`, true, "|", []string{"git", "log", "|", "head", "-5"}},
		{`a||b 'c|d'`, true, "|", []string{"a", "||", "b", "c|d"}},
		{`x=1 "" y`, false, "", []string{"x=1", "", "y"}},
	}
	for _, c := range cases {
		got, err := ptShlexOpts(c.in, c.comments, c.punct)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: got %q %v want %q", c.in, got, err, c.want)
		}
	}
	if _, err := ptShlexOpts(`'open`, true, ""); err == nil {
		t.Error("unclosed quote")
	}
}

// Expectations derived from pipeline_analyzer.is_read_only_pipeline and
// tests/test_pipeline_analyzer.py.
func TestPtIsReadOnlyPipeline(t *testing.T) {
	cases := []struct {
		cmd    string
		ro     bool
		reason string
	}{
		{"git log --oneline | head -20", true, "all-stages-read-only"},
		{"git push", false, "stage-1:git-forbidden-subcmd:push"},
		{"ls > out.txt", false, "stage-1:file-redirect-write"},
		// "2>/dev/null" as one token still expects a target word after it
		{"ls 2>/dev/null", false, "stage-1:file-redirect-write"},
		{"ls 2> /dev/null", true, "all-stages-read-only"},
		{"ls 2>&1 | grep x", true, "all-stages-read-only"},
		{"echo $(rm x)", false, "contains-command-substitution"},
		{"ls\nrm x", false, "contains-newline-injection"},
		{"cat a|rm", false, "glued-operator-in-token:a|rm"},
		{"grep -E '(a|b)' f", true, "all-stages-read-only"},
		{"sleep 1 &", false, "bare-ampersand-async"},
		{"npm install", false, "stage-1:not-whitelisted:npm"},
		{"python script.py", false, "stage-1:python-not-whitelisted"},
		{"python -m pytest -q", true, "all-stages-read-only"},
		{"sed -i s/a/b/ f", false, "stage-1:sed-in-place"},
		{"git branch -Df x", false, "stage-1:git-branch-destructive-flag:-Df"},
		{"kubectl get secrets", false, "stage-1:kubectl-secrets"},
		{"gh pr view 1", true, "all-stages-read-only"},
		{"gh pr merge 1", false, "stage-1:gh-forbidden-action:merge"},
		{"docker compose up", false, "stage-1:docker-compose-side-effect"},
		{"sqlite3 db 'DELETE FROM t'", false, "stage-1:sqlite3-mutation:delete"},
		{"find . -delete", false, "stage-1:find-destructive-flag:-delete"},
		{"echo 'unclosed", false, "unparseable-quoting"},
		{"", false, "empty-or-non-string"},
		{"  ", false, "whitespace-only"},
		{"FOO=1", false, "stage-1:env-only-stage"},
		{"cd repo && make", false, "stage-1:not-whitelisted:cd"},
	}
	for _, c := range cases {
		ro, reason := ptIsReadOnlyPipeline(c.cmd)
		if ro != c.ro || reason != c.reason {
			t.Errorf("%q: got %v %q want %v %q", c.cmd, ro, reason, c.ro, c.reason)
		}
	}
}

func TestPtRejectCategory(t *testing.T) {
	cases := map[string]string{
		"glued-operator-in-token:;":     "glued-operator-in-token",
		"stage-1:not-whitelisted:cd":    "not-whitelisted",
		"stage-12:file-redirect-write":  "file-redirect-write",
		"contains-command-substitution": "contains-command-substitution",
		"Weird Reason!!":                "weird-reason",
		"":                              "unknown",
		"python-m-whitelisted-module":   "python-m-whitelisted-module",
	}
	for in, want := range cases {
		if got, ok := ptRejectCategory(in); !ok || got != want {
			t.Errorf("%q: got %q %v want %q", in, got, ok, want)
		}
	}
}

func TestPtEligibleEffectiveAndPipe(t *testing.T) {
	re := ptGateRegex()
	eff := map[string]string{
		"cd repo && git status":         "git status",
		"export X=1; git diff":          "git diff",
		"git -C /repo status":           "git status",
		"cd repo && npm install":        "",
		"git status":                    "", // already the effective command
		"cd repo && git show HEAD:a.py": "",
		"cd repo && git log":            "", // git_log is not an allowed pattern
		"A=1 B=2 rg TODO src":           "rg TODO src",
	}
	for cmd, want := range eff {
		got, ok := ptEligibleEffective(cmd)
		if !ok || got != want {
			t.Errorf("eligible_effective(%q) = %q %v want %q", cmd, got, ok, want)
		}
	}
	pipe := map[string]bool{
		"cd repo && git log | head": true, "rg TODO src | sort": true, "git diff | sort": false,
		"npm ls | head -50": false, "grep x f | wc -l": true, // wc is the producer (disk_stats) "cd x": false, "git status && git log": false,
		"ls -la | tail -5": false, "ls -la | tail": true,
	}
	for cmd, want := range pipe {
		got, ok := ptClassifySafePipeline(re, cmd)
		if !ok || got != want {
			t.Errorf("classify_safe_pipeline(%q) = %v %v want %v", cmd, got, ok, want)
		}
	}
}

func TestPtClassifyByShapeAndGate(t *testing.T) {
	build := strings.Repeat("   Compiling crate v0.1.0\n", 30)
	if got, ok := ptClassifyByShape(build, "./build.sh"); !ok || !got {
		t.Error("cargo-like build output by shape")
	}
	if got, ok := ptClassifyByShape(build, "./deploy.sh"); !ok || got {
		t.Error("deploy is never shape-compressed")
	}
	if got, ok := ptClassifyByShape("a\nb\n", "make"); !ok || got {
		t.Error("too short")
	}
	re := ptGateRegex()
	out := strings.Repeat("some line of output\n", 10)
	if why, build, _, ok := ptNotReadOnlyGate(re, "terraform apply -auto-approve", out); !ok || build || why != "stage-1:not-whitelisted:terraform" {
		t.Errorf("terraform apply: %q %v %v", why, build, ok)
	}
	if _, _, _, ok := ptNotReadOnlyGate(re, "git status", out); ok {
		t.Error("read-only commands go to compression")
	}
	if why, build, _, ok := ptNotReadOnlyGate(re, "make all", strings.Repeat("x\n", 40)); !ok || !build || why == "" {
		t.Errorf("build commands with 25+ lines go to the build compressor: %q %v %v", why, build, ok)
	}
	if g, r, ok := ptBashGate("curl -s https://example.com/api", strings.Repeat("{\"a\": 1}\n", 20)); !ok || g != "not_read_only" || r != "not-whitelisted" {
		t.Errorf("curl: %s %s %v", g, r, ok)
	}
}
