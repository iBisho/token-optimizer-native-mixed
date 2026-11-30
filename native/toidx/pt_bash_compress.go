package main

// pt_bash_compress.go: bash_compress slice 4b-3, the hook tail of the
// read-only compression path (bash_compress_hook._run after compress()):
// the 10% gate, the visibility guard, archive_original + the archive
// pointer, the baseline invariant, the final emit gate, the savings row
// (compression_log), the coverage row and updatedToolOutput. Ported for the
// patterns pt_compress_git.go compresses; everything else hands off.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ptPluginRoot is the resolved plugin root the runner runs from (set by
// runPostTool): refetch_fingerprint.measure_py_path lives under it.
var ptPluginRoot string

// ptShellPath is refetch_fingerprint.shell_path.
func ptShellPath(p string) string {
	safe := func(s string) bool {
		if s == "" {
			return false
		}
		for _, r := range s {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_./:@%+=,-", r)) {
				return false
			}
		}
		return true
	}
	text := p
	if runtime.GOOS == "windows" {
		text = strings.ReplaceAll(text, `\`, "/")
		if safe(text) && !strings.Contains(text, "%") {
			return text
		}
		if !strings.ContainsAny(text, "$`%") {
			return `"` + text + `"`
		}
		if !strings.Contains(text, "'") {
			return "'" + text + "'"
		}
	}
	if safe(text) {
		return text
	}
	if !strings.Contains(text, "'") {
		return "'" + text + "'"
	}
	for _, ch := range []string{`\`, `"`, "$", "`"} {
		text = strings.ReplaceAll(text, ch, `\`+ch)
	}
	return `"` + text + `"`
}

// ptExpandCommand is refetch_fingerprint.expand_command(key); ok=false when
// the measure.py path cannot be resolved the way Python resolves it.
func ptExpandCommand(key string) (string, bool) {
	if ptPluginRoot == "" {
		return "", false
	}
	dir, ok := ptResolveExisting(filepath.Join(ptPluginRoot, "skills", "token-optimizer", "scripts"))
	if !ok {
		return "", false
	}
	py := "python3"
	if runtime.GOOS == "windows" {
		py = "python"
	}
	return py + " " + ptShellPath(filepath.Join(dir, "measure.py")) + " expand " + key, true
}

// ptCompressJob is the planned compression tail.
type ptCompressJob struct {
	helped      bool   // comp_helped
	candidate   string // what is emitted when the archive lands ("" = under_10pct)
	key, sid    string // archive key and CLAUDE_SESSION_ID used for the archive
	pattern     string // _detect_pattern(command) for the coverage row
	cleaned     string
	feature     string
	logCommand  string // redact_credentials(command)[:100]
	removedToks int64
}

// ptCompressPlan plans the read-only compression path for stdout of 100+
// characters (the error gates already passed); ok=false hands off.
//
// compressCommand is the command the compressor reads (the eligible
// effective command of a harmless-prefix chain, else command itself); the
// archive key, the coverage pattern, the log and the emit gate use command.
func ptCompressPlan(command, compressCommand, stdout, stderr string, exitCode *int64, exitNonZero bool, sessionEnv string) (*ptCompressJob, bool) {
	if pyStrip(os.Getenv("TOKEN_OPTIMIZER_LARGE_OUTPUT")) != "" {
		return nil, false
	}
	cleaned := ptStripANSI(stdout)
	compressed, ok := ptCompressBash(compressCommand, cleaned, exitCode, exitNonZero, stderr)
	if !ok {
		return nil, false
	}
	pattern, ok := ptDetectPattern(command)
	if !ok {
		return nil, false
	}
	effPattern, ok := ptDetectPattern(compressCommand)
	if !ok {
		return nil, false
	}
	j := &ptCompressJob{pattern: pattern, cleaned: cleaned, sid: sessionEnv}
	orig := ptEstimateTokens(cleaned)
	j.helped = compressed != "" && compressed != cleaned &&
		(orig == 0 || 1.0-float64(ptEstimateTokens(compressed))/float64(orig) >= 0.10)
	if !j.helped {
		return j, true
	}
	isSearch := effPattern == "search_results"
	feat := "bash_compress_pipeline"
	if strings.Contains(compressed, "[Folded noisy matches:") {
		feat = "bash_search_noise_fold"
	} else if f := ptFeatureForCommand(compressCommand, cleaned); f != "" {
		feat = f
	}
	j.feature = feat
	vis, eg := ptVisRegex(), ptEmitGateRegex()
	compressed = ptEnforceVisibility(vis, cleaned, compressed, isSearch, ptIn(feat, "cmd_git_diff_stat", "cmd_git_ls"))
	sid := sessionEnv
	if sid == "" {
		sid = "unknown"
	}
	if !ptSessionIDOK(sid) {
		return nil, false // a random fallback archive dir
	}
	j.sid = sid
	j.key = ptSHA256Hex(sessionEnv + "|" + command + "|" + stdout)[:16]
	expand, ok := ptExpandCommand(j.key)
	if !ok {
		return nil, false
	}
	if _, ok := redactCredentials(stdout, false); !ok {
		return nil, false
	}
	withPointer := ptBuildArchivePointer(compressed, pyStrLen(stdout), expand)
	pointerOnly := ptBuildArchivePointer("", pyStrLen(stdout), expand)
	cand := ptEnforceBaselineSafe(vis, withPointer, stdout, true, pointerOnly, false, 2206)
	if cand != stdout {
		cand = ptGateOrRaw(eg, stdout, cand, feat, "Bash", command, exitCode, true)
	}
	if cand == stdout {
		return j, true // under_10pct after the gates
	}
	j.candidate = cand
	red, ok := redactCredentials(command, false)
	if !ok {
		return nil, false
	}
	j.logCommand = pyHead(red, 100)
	j.removedToks = max(0, ptTokensOf(cleaned)-ptTokensOf(cand))
	if !ptCompressionLogSure() {
		return nil, false
	}
	return j, true
}

// ptArchiveOriginal is archive_result.archive_original(content, sid, key,
// "Bash") followed by archive_entry_exists.
func ptArchiveOriginal(snap, sid, key, content string) bool {
	safe, ok := redactCredentials(content, false)
	if !ok {
		return false
	}
	dir := filepath.Join(snap, "tool-archive", sid)
	if st, err := os.Lstat(dir); err == nil && (st.Mode()&os.ModeSymlink != 0 || !st.IsDir()) {
		return false
	}
	if pyMkdir(dir, 0o700) != nil || os.Chmod(dir, 0o700) != nil {
		return false
	}
	lock := newPtLease(filepath.Join(snap, "tool-archive", ".locks", sid+".lease"), 0.075, false)
	if !lock.acquire() {
		return false
	}
	meta := pyObj{{"tool_name", "Bash"}, {"tool_use_id", key}, {"args_hash", nil}, {"file_path", nil}, {"language", nil},
		{"chars", pyStrLen(safe)}, {"original_chars", pyStrLen(content)}, {"tokens_est", int64(float64(pyStrLen(safe)) / ptCodeCharsPerTok)},
		{"truncated", false}, {"timestamp", rdPyISOUTC(time.Now())}, {"archived_from", "compress_with_preservation"}}
	written := func() bool {
		defer lock.release()
		marker := filepath.Join(dir, ".active")
		if err := ptTouch(marker); err == nil {
			_ = os.Chmod(marker, 0o600)
		}
		entry := filepath.Join(dir, key+".json")
		if ptUnsafeEntry(entry) {
			return false
		}
		tmp, err := os.CreateTemp(dir, "."+key+".json.*.tmp")
		if err != nil {
			return false
		}
		_, werr := tmp.WriteString(pyDumps(append(append(pyObj(nil), meta...), pyKV{"response", safe}), true, false))
		if cerr := tmp.Close(); werr != nil || cerr != nil {
			os.Remove(tmp.Name())
			return false
		}
		_ = os.Chmod(tmp.Name(), 0o600)
		if os.Rename(tmp.Name(), entry) != nil {
			os.Remove(tmp.Name())
			return false
		}
		_ = os.Chmod(entry, 0o600)
		manifest := filepath.Join(dir, "manifest.jsonl")
		if ptUnsafeEntry(manifest) {
			return false
		}
		f, err := os.OpenFile(manifest, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return false
		}
		_, werr = f.WriteString(pyDumps(meta, true, false) + ptTextNewline())
		if cerr := f.Close(); werr != nil || cerr != nil {
			return false
		}
		_ = os.Chmod(manifest, 0o600)
		return true
	}()
	if !written {
		return false
	}
	st, err := os.Lstat(filepath.Join(dir, key+".json"))
	return err == nil && st.Mode().IsRegular()
}

// run performs the tail; it returns the stdout envelope ("" = none) and the
// coverage row is written here.
func (j *ptCompressJob) run(r *ptRun, stdout, stderr, nudge, covSID string) string {
	under := func() string {
		ptCoverageFull(r.snap, "under_10pct", "read_only", j.pattern, stdout, 0, covSID)
		if nudge == "" {
			return ""
		}
		r.redactStatus()
		return ptUpdatedToolOutput(stdout, stderr, nudge)
	}
	if !j.helped {
		return under()
	}
	// The original is archived before the baseline invariant and the emit
	// gate run, so it stays on disk when they fall back to raw stdout.
	r.redactStatus()
	if !ptArchiveOriginal(r.snap, j.sid, j.key, stdout) || j.candidate == "" {
		return under()
	}
	ptLogCompressionEvent(r.snap, ptCompressionEvent{feature: j.feature, sessionID: covSID, commandPattern: j.logCommand,
		tier: "measured", verified: true, qualityPreserved: true,
		originalTokens: ptEstimateTokens(j.cleaned), compressedTokens: ptEstimateTokens(j.candidate)})
	ptCoverageFull(r.snap, "compressed", "read_only", j.pattern, stdout, j.removedToks, covSID)
	return ptUpdatedToolOutput(j.candidate, stderr, nudge)
}

// ptUpdatedToolOutput is _emit_updated_tool_output (no redaction warning:
// custom patterns are ruled out by the plan).
func ptUpdatedToolOutput(stdout, stderr, nudge string) string {
	hso := pyObj{{"hookEventName", "PostToolUse"},
		{"updatedToolOutput", pyObj{{"stdout", stdout}, {"stderr", stderr}, {"interrupted", false}, {"isImage", false}}}}
	if nudge != "" {
		hso = append(hso, pyKV{"additionalContext", nudge})
	}
	return pyDumps(pyObj{{"hookSpecificOutput", hso}}, true, false) + "\n"
}
