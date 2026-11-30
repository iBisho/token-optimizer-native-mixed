package main

// pt_warm.go: compile the regexp sets a PostToolUse plan is going to need in
// parallel. Every set is behind its own sync.Once and is independent of the
// others (a set that uses another calls that set's Once), so the plan's own
// calls simply wait for the set they need and get exactly what a sequential
// compile would have produced.

import "strings"

func ptWarmRegexps(in map[string]any) {
	tool, _ := in["tool_name"].(string)
	var sets []func()
	add := func(fs ...func()) { sets = append(sets, fs...) }
	redaction := func() { _, _ = rdEngineGet() }
	switch {
	case strings.Contains(tool, "Bash"):
		add(redaction, func() { ptThrashRegex() }, func() { ptExitRegex() }, func() { ptIntelRegex() })
		resp, _ := in["tool_response"].(map[string]any)
		if out, _ := resp["stdout"].(string); len(out) >= 100 {
			add(func() { ptGateRegex() }, func() { ptRewriteRegex() }, func() { ptErrGateRegex() }, func() { ptVisRegex() },
				func() { ptCoreRegex() }, func() { ptGitRegex() }, func() { ptEmitGateRegex() }, func() { ptRunnerRegex() },
				func() { ptSearchRegex() }, func() { ptFindRegex() }, func() { ptMiscRegex() }, func() { ptBuildRegex() },
				func() { ptExtraRegex() })
		}
	case tool == "Grep" || tool == "Glob":
		add(redaction, func() { ptIntelRegex() }, func() { ptVisRegex() }, func() { ptEmitGateRegex() }, func() { ptBuiltinRegex() })
	}
	for _, f := range sets {
		go f()
	}
}
