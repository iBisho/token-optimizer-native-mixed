package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The expectations are what CPython's recovery_output.is_expand_command
// returned for the same commands (Windows, this checkout's scripts dir).
func TestPtIsExpandCommand(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows paths")
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot = "" }()
	dir, ok := ptRecoveryScriptsDir("recovery_output.py")
	if !ok {
		t.Fatal("scripts dir does not resolve")
	}
	M := filepath.Join(dir, "measure.py")
	F := strings.ReplaceAll(M, `\`, "/")
	S := ptShellPath(M)
	cases := []struct {
		name, cmd string
		want      bool
		unsure    bool
	}{
		{"hint", "python " + S + " expand abcd1234", true, false},
		{"hint_runtime", "python " + S + " --runtime claude-code expand abcd1234", true, false},
		{"hint_bracket", "python " + S + " expand abcd1234]", true, false},
		{"hint_flags", "python " + S + " expand abcd1234 --lines 5 --match foo", true, false},
		{"hint_bad_flag", "python " + S + " expand abcd1234 --nope 1", false, false},
		{"hint_semicolon", "python " + S + " expand abcd1234; ls", false, false},
		{"raw_backslash", "python " + M + " expand k", true, false},
		{"raw_single_quote", "python '" + M + "' expand k", true, false},
		{"py_fwd", "python " + F + " expand k --lines 5", true, false},
		{"python3_dq", `python3 "` + F + `" expand k`, true, false},
		{"pyexe", "py.exe " + F + " expand k", true, false},
		{"upper_exe", "PYTHON.EXE " + F + " expand k", true, false},
		{"runtime_pin_tokens", "python " + F + " --runtime claude-code expand k", true, false},
		{"semicolon", "python " + F + " expand k; ls", false, false},
		{"match_dollar", "python " + F + ` expand k --match "a$b"`, false, false},
		{"match_semicolon_quoted", "python " + F + ` expand k --match "a;b"`, true, false},
		{"bogus_flag", "python " + F + " expand k --bogus 1", false, false},
		{"bracket", "python " + F + " expand k]", true, false},
		{"relative", "python measure.py expand k", false, false},
		{"unix_style", "python /c/x/measure.py expand k", false, false},
		{"nonexistent", "python C:/nope/measure.py expand k", false, false},
		{"dotdot", "python " + F + "/../measure.py expand k", true, true}, // Python: True, this port hands off
		{"lowercase_path", "python " + strings.ToLower(F) + " expand k", true, false},
		{"other_file", "python " + F + ".bak expand k", false, false},
		{"echo", "echo hi expand there", false, false},
		{"sq_path", "python '" + F + "' expand k", true, false},
		{"session_ok", `python "` + F + `" expand k --session a_b`, true, false},
		{"session_space", "python " + F + " expand k --session 'a b'", false, false},
		{"split_word", "python " + F + " e'xpand' k", true, false},
		{"long", "python " + strings.Repeat("a", 17000) + " expand k", false, false},
		{"unclosed", "python " + F + " expand k 'oops", false, false},
		{"no_key", "python " + F + " expand", false, false},
		{"dash_key", "python " + F + " expand -x", false, false},
		{"comment", "python " + F + " expand k # note", true, false},
		{"andand", "python " + F + " expand k && echo hi", false, false},
		{"cd_prefix", "cd x && python " + F + " expand k", false, false},
		{"py312", "python3.12 " + F + " expand k", true, false},
		{"py3x", "python3.x " + F + " expand k", false, false},
		{"pipe", "python " + F + " expand k | head", false, false},
		{"redirect", "python " + F + " expand k > out.txt", false, false},
		{"flag_no_value", "python " + F + " expand k --lines", false, false},
		{"runtime_bad", "python " + F + " --runtime Bad expand k", false, false},
		{"path_dir_only", "python " + F[:strings.LastIndex(F, "/")] + " expand k", false, false},
		{"trailing_slash", "python " + F + "/ expand k", true, false},
		{"double_slash", "python " + strings.ReplaceAll(F, "/", "//") + " expand k", true, false},
		{"backslash_tokens", "python " + strings.ReplaceAll(M, `\`, `\\`) + " expand k", true, false},
		{"unc", `python //host/share/measure.py expand k`, false, true},
		{"unc_shlex_escape", `python \\host\share\measure.py expand k`, false, false}, // shlex leaves \host\share: not absolute
	}
	for _, c := range cases {
		got, sure := ptIsExpandCommand(c.cmd)
		if sure == c.unsure {
			t.Errorf("%s: sure = %v, want %v", c.name, sure, !c.unsure)
			continue
		}
		if sure && got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPtRecoveryShellTools(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows paths")
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ptPluginRoot = root
	defer func() { ptPluginRoot = "" }()
	hint, ok := ptExpandCommand("abcd1234")
	if !ok {
		t.Fatal("expand command")
	}
	for _, tool := range []string{"Bash", "PowerShell"} {
		in := map[string]any{"tool_input": map[string]any{"command": hint}}
		if rec, sure := ptRecovery(tool, in); !rec || !sure {
			t.Errorf("%s hint: rec=%v sure=%v", tool, rec, sure)
		}
		in = map[string]any{"tool_input": map[string]any{"command": "ls expand"}}
		if rec, sure := ptRecovery(tool, in); rec || !sure {
			t.Errorf("%s ls: rec=%v sure=%v", tool, rec, sure)
		}
	}
	// Not a shell tool, a non-str command, a missing command: never recovery.
	if rec, sure := ptRecovery("Read", map[string]any{"tool_input": map[string]any{"command": hint}}); rec || !sure {
		t.Error("Read tool")
	}
	if rec, sure := ptRecovery("Bash", map[string]any{"tool_input": map[string]any{"command": 5.0}}); rec || !sure {
		t.Error("numeric command")
	}
	// Without a plugin root a command that looks like a hint is not judged;
	// a relative script path never is a hint, so it needs no root.
	ptPluginRoot = ""
	if _, sure := ptRecovery("Bash", map[string]any{"tool_input": map[string]any{"command": "python C:/x/measure.py expand x"}}); sure {
		t.Error("no plugin root must hand off")
	}
	// A plugin tree that holds only measure.py (the golden replay sandbox)
	// still judges a path that does not exist, and a hint is not that path.
	sandbox := t.TempDir()
	scripts := filepath.Join(sandbox, "skills", "token-optimizer", "scripts")
	if err := os.MkdirAll(scripts, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(scripts, "measure.py"), "")
	ptPluginRoot = sandbox
	for _, cmd := range []string{"py C:/nope/measure.py expand abc --lines 5", "py /c/x/measure.py expand abc"} {
		if rec, sure := ptRecovery("Bash", map[string]any{"tool_input": map[string]any{"command": cmd}}); rec || !sure {
			t.Errorf("%s: rec=%v sure=%v", cmd, rec, sure)
		}
	}
	ptPluginRoot = ""
	if rec, sure := ptRecovery("Bash", map[string]any{"tool_input": map[string]any{"command": "python measure.py expand x"}}); rec || !sure {
		t.Errorf("relative script: rec=%v sure=%v", rec, sure)
	}
	if ptWhy := ptHandOffReason("plan"); ptWhy != "expand_recovery" {
		t.Errorf("reason %q", ptWhy)
	}
}
