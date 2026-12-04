//go:build windows

package main

// ss_eh_misc_welcome_windows.go: lifecycle._show_v5_welcome() as the
// ensure-health v5_welcome block prints it (redirect_stdout to stderr, so it
// only reaches the diagnostics log), with _get_v5_feature_status() over
// measure.V5_FEATURES (keep-warm is skipped on Windows).

import (
	"strings"
)

type ssV5Feature struct {
	name, envVar, configKey, label, what, risk string
	def, recommended                           bool
	envTruthy                                  string // env_truthy_value ("" = none)
}

// ssV5Features is measure.V5_FEATURES in its dict order, without keepwarm.
var ssV5Features = []ssV5Feature{
	{"quality_nudges", "TOKEN_OPTIMIZER_QUALITY_NUDGES", "v5_quality_nudges", "Quality Nudges",
		"Warns you when your context quality drops suddenly (e.g., from 85 to 60).",
		"None. Only adds a short warning to context, never removes anything.", true, true, ""},
	{"context_size_advisory", "TOKEN_OPTIMIZER_CONTEXT_ADVISORY", "v5_context_size_advisory", "Context-Size Advisory",
		"Once a session passes ~350K live-context tokens, gently notes that a checkpoint exists and compaction is an option at a safe pause.",
		"None. Adds one short advisory at most once per session.", true, true, ""},
	{"loop_detection", "TOKEN_OPTIMIZER_LOOP_DETECTION", "v5_loop_detection", "Loop Detection",
		"Detects when the AI is stuck retrying the same thing and warns you.",
		"None. Only adds a short warning to context, never removes anything.", true, true, ""},
	{"delta_mode", "TOKEN_OPTIMIZER_READ_CACHE_DELTA", "v5_delta_mode", "Delta Mode (Smart Re-reads)",
		"When the AI re-reads a file after editing it, shows only what changed instead of the whole file.",
		"Low. If the AI needed the full file to understand the change in context, the diff alone might not be enough. This is why we fall back to full re-read on large changes (>1500 chars) and big files (>2000 lines).",
		true, true, ""},
	{"structure_map_beta", "TOKEN_OPTIMIZER_STRUCTURE_MAP", "v5_structure_map_beta", "Structure Map Measurement",
		"Logs compression events when structure map fires, so you can track actual savings via compression-stats.",
		"None. Local SQLite writes only. The actual substitution is controlled by the read-cache mode, not this flag.",
		false, true, "beta"},
	{"bash_compress", "TOKEN_OPTIMIZER_BASH_COMPRESS", "v5_bash_compress", "Bash Output Compression",
		"Rewrites 'git status', 'pytest', 'npm install' etc. to return compressed summaries instead of verbose output.",
		"Low. Compression is lossy by design: 'git diff' truncates to 30 lines on large diffs, 'pytest' shows pass/fail counts but strips individual passing tests, 'git log' drops merge commit details. For routine checks this is fine. For careful diff review or debugging specific test failures, set TOKEN_OPTIMIZER_BASH_COMPRESS=0 to disable temporarily.",
		true, true, ""},
	{"first_read_shadow", "TOKEN_OPTIMIZER_FIRST_READ_SHADOW", "v5_first_read_shadow", "First-Read Skeleton (master switch)",
		"Master switch for the first-read skeleton feature. Off disables BOTH the active skeleton serving and the shadow measurement -- first reads pass through untouched.",
		"Low. The full file is always one `expand <key>`, ranged Read, or direct Edit away, and the original is archived before any substitution (fail-open: if archiving fails, the full file is served).",
		true, true, ""},
	{"first_read_active", "TOKEN_OPTIMIZER_FIRST_READ_ACTIVE", "v5_first_read_active", "First-Read Skeleton (serve, not just measure)",
		"When on, validated CODE cohorts are served a structural skeleton (signatures/imports) on first read instead of the full file. When off, those cohorts are measured only and served full.",
		"Low. Code skeletons preserve structure; the full file is always recoverable. Set TOKEN_OPTIMIZER_FIRST_READ_ACTIVE=0 (or toggle here) to serve full content while keeping measurement.",
		true, true, ""},
}

// ssV5Interpret is plugin_env.interpret_flag_value(v, env_truthy_value=tv)
// close enough for a log-only banner: (decision, decisive).
func ssV5Interpret(v any, tv string) (bool, bool) {
	if tv != "" {
		if s, ok := v.(string); ok {
			w := strings.ToLower(pyStrip(s))
			if w == tv {
				return true, true
			}
			switch w {
			case "0", "false", "no", "off", "":
				return false, true
			}
			return false, false
		}
	}
	return ptQInterpretFlag(v)
}

// ssV5Enabled is _is_v5_feature_enabled(name).
func ssV5Enabled(c *ssCtx, f ssV5Feature) (enabled, envSet bool) {
	if v, set := c.env.resolveFeatureEnv(f.envVar); set {
		envSet = true
		if r, ok := ssV5Interpret(v, f.envTruthy); ok {
			return r, envSet
		}
	}
	if v := c.readConfigFlag(f.configKey, nil); v != nil {
		if r, ok := ssV5Interpret(v, f.envTruthy); ok {
			return r, envSet
		}
	}
	return f.def, envSet
}

// ssV5WelcomeText is the text _show_v5_welcome prints.
func ssV5WelcomeText(c *ssCtx) string {
	rule := "  " + strings.Repeat("=", 68)
	lines := []string{"", rule, "  Token Optimizer v5: Active Compression", rule, "",
		"  Hi! Token Optimizer just got smarter. It can now actively reduce",
		"  the tokens your sessions use -- not just measure them.", "",
		"  Here's what's new. You can turn any of these on or off anytime",
		"  from the dashboard (token-dashboard) or with the command:",
		"    measure.py v5 enable <feature>",
		"    measure.py v5 disable <feature>", ""}
	for _, f := range ssV5Features {
		enabled, envSet := ssV5Enabled(c, f)
		mark := "[OFF]"
		if enabled {
			mark = "[ON]"
		}
		rec := ""
		if f.recommended && !envSet {
			rec = " (recommended)"
		}
		lines = append(lines, "  "+mark+" "+f.label+rec, "       What it does: "+f.what, "       Risk: "+f.risk, "")
	}
	lines = append(lines, "  "+strings.Repeat("-", 68),
		"  DEFAULTS (what's on right now):",
		"    - Quality Nudges      ON  (harmless, just warnings)",
		"    - Loop Detection      ON  (harmless, just warnings)",
		"    - Delta Mode          ON  (smart re-reads, big savings)",
		"    - Bash Compression    ON  (lossy, disable: TOKEN_OPTIMIZER_BASH_COMPRESS=0)",
		"    - Structure Map        ON  (soft-block, measurement: TOKEN_OPTIMIZER_STRUCTURE_MAP=beta)",
		"",
		"  Want to change these? Three ways:",
		"    1. Dashboard:  token-dashboard  (visit the Manage tab)",
		"    2. CLI:        measure.py v5 enable|disable <feature>",
		"    3. Env var:    TOKEN_OPTIMIZER_<NAME>=0 in your shell",
		"",
		"  Full docs: measure.py v5 info <feature>",
		"  All your data stays 100% local on your machine.",
		"",
		"DATA NOTICE",
		"Token Optimizer stores the following data locally on your machine:",
		"  - Session metrics and trends (trends.db)",
		"  - Checkpoint snapshots with truncated conversation context",
		"  - Quality score cache",
		"  - Tool output archives (auto-deleted after 24h)",
		"  - Per-session file read cache (auto-deleted after 48h)",
		"",
		"No data is transmitted externally. Zero network calls. Zero telemetry.",
		"Run 'measure.py consent --show' to check consent status.",
		"Run 'measure.py purge --confirm' to delete all Token Optimizer data.",
		"")
	return strings.Join(lines, "\n") + "\n"
}
