package main

// pt_pipe_compress.go: Step 2 of bash_compress_hook's not-read-only branch,
// pipe_file_compress.hook_try_pipe_compress: a safe read-only pipeline (or
// harmless-prefix chain) is compressed as its producer command, archived with
// an expand pointer and emitted when the emit gate passes; otherwise the hook
// goes on to the build-output branch / the not_read_only row.

import "strings"

type ptPipeJob struct {
	archive     bool   // archive_and_wrap writes the original
	sid, key    string // archive dir session and key
	candidate   string // the emitted output; "" = None (fall through)
	pattern     string
	cleaned     string
	stdout      string
	logCommand  string
	removedToks int64
}

// ptPipePlan plans hook_try_pipe_compress; ok=false hands off.
func ptPipePlan(command, stdout, stderr string, exitCode *int64, exitNonZero bool, sessionEnv string) (*ptPipeJob, bool) {
	re, fre, eg, vis := ptGateRegex(), ptFindRegex(), ptEmitGateRegex(), ptVisRegex()
	if re == nil || fre == nil || eg == nil || vis == nil {
		return nil, false
	}
	var cls ptPipeClass
	found, ok := ptClassifySafePipelineInner(re, command, &cls)
	if !ok {
		return nil, false
	}
	j := &ptPipeJob{pattern: cls.pattern, stdout: stdout}
	if !found {
		return j, true
	}
	// compress_pipe
	if stdout == "" || pyStrLen(stdout) < 100 || len(pySplitlines(stdout)) < 15 {
		return j, true
	}
	if ptLooksLikeFailureBC(exitCode, exitNonZero, stderr) || pyStrip(stderr) != "" {
		return j, true
	}
	cleaned := ptStripANSI(stdout)
	if pyStrLen(cleaned) < 100 || len(pySplitlines(cleaned)) < 15 {
		return j, true
	}
	quoted := make([]string, len(cls.producer))
	for i, t := range cls.producer {
		quoted[i] = pyShlexQuote(fre, t)
	}
	zero := int64(0)
	rc := exitCode
	if rc == nil {
		rc = &zero // returncode or 0
	}
	compressed, ok := ptCompressBash(strings.Join(quoted, " "), cleaned, rc, exitNonZero, stderr)
	if !ok {
		return nil, false
	}
	if compressed == "" || compressed == cleaned {
		return j, true
	}
	orig := ptEstimateTokens(cleaned)
	if orig <= 0 || 1.0-float64(ptEstimateTokens(compressed))/float64(orig) < 0.10 {
		return j, true
	}
	comp := ptGateOrNone(eg, cleaned, compressed, "pipe_compress", "Bash", command, exitCode, false)
	if comp == "" {
		return j, true
	}
	// archive_and_wrap
	sid := sessionEnv
	if sid == "" {
		sid = "unknown"
	}
	if !ptSessionIDOK(sid) {
		return nil, false
	}
	j.archive, j.sid = true, sid
	j.key = ptSHA256Hex(sessionEnv + "|" + command + "|" + stdout)[:16]
	expand, ok := ptExpandCommand(j.key)
	if !ok {
		return nil, false
	}
	if _, ok := redactCredentials(stdout, false); !ok {
		return nil, false
	}
	wrapped := ptEnforceBaselineSafe(vis, ptBuildArchivePointer(comp, pyStrLen(stdout), expand), stdout, true,
		ptBuildArchivePointer("", pyStrLen(stdout), expand), false, 2206)
	j.candidate = ptGateOrNone(eg, stdout, wrapped, "pipe_compress", "Bash", command, exitCode, true)
	if j.candidate == "" {
		return j, true
	}
	j.cleaned = cleaned
	red, ok := redactCredentials(command, false)
	if !ok {
		return nil, false
	}
	j.logCommand = pyHead(red, 100)
	j.removedToks = max(0, ptTokensOf(cleaned)-ptTokensOf(j.candidate))
	if !ptCompressionLogSure() {
		return nil, false
	}
	return j, true
}

// run archives the original and logs the event; it returns the emitted
// output, or "" when the hook goes on to its next step.
func (j *ptPipeJob) run(r *ptRun, covSID string) string {
	if j == nil || !j.archive {
		return ""
	}
	r.redactStatus()
	if !ptArchiveOriginal(r.snap, j.sid, j.key, j.stdout) || j.candidate == "" {
		return ""
	}
	ptLogCompressionEvent(r.snap, ptCompressionEvent{feature: "pipe_compress", sessionID: covSID, commandPattern: j.logCommand,
		tier: "measured", verified: true, qualityPreserved: true,
		originalTokens: ptEstimateTokens(j.cleaned), compressedTokens: ptEstimateTokens(j.candidate)})
	return j.candidate
}
