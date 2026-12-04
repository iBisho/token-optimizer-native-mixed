package main

// ss_routing.go: the SessionStart "routing-default" step
// (hooks/sessionstart_runner.py _sub_routing_default ->
// _measure/routing_default.session_start) in Go.
//
// It injects the byte-stable MODEL_ROUTING block into the global instruction
// file (<CLAUDE_DIR>/CLAUDE.md, injection.inject_managed_block with the stamp
// pinned to the first-injection date), stamps routing_injected_at once and
// appends routing_intervals.jsonl (record_injection), honours
// TOKEN_OPTIMIZER_ROUTING=0 and routing_removed_at, and offers the first-run
// audit once (once-audit-offer.json). Each notice is printed as
// {"systemMessage": notice}.
//
// The step is planned read-only first (ssRoutingPlanFor) and then committed,
// so every hand-off happens before this step writes anything. The steady state
// (block current, markers set) reads two markers and CLAUDE.md and writes
// nothing (the failure-marker unlink is skipped when the file is absent).

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	ssRoutingEnvFlag    = "TOKEN_OPTIMIZER_ROUTING"
	ssRoutingInjected   = "routing_injected_at"
	ssRoutingRemoved    = "routing_removed_at"
	ssRoutingAuditOffer = "once-audit-offer.json"
	ssRoutingFailure    = "routing_injection_failure"
	ssRoutingHistory    = "routing_intervals.jsonl"
	ssRoutingTrimsFile  = "structural_trims.jsonl" // structural_ledger.TRIMS_FILE
	ssRoutingAuditText  = "[Token Optimizer] Run /token-optimizer to find and apply setup trims."
	// _INJECT_NOTICE.format(name=target.name); the target is always CLAUDE.md.
	ssRoutingNotice = "[Token Optimizer] Added model-routing guidance to CLAUDE.md. Opt out: TOKEN_OPTIMIZER_ROUTING=0."

	ssRoutingOpen  = "<!-- TOKEN_OPTIMIZER:MODEL_ROUTING -->"
	ssRoutingClose = "<!-- /TOKEN_OPTIMIZER:MODEL_ROUTING -->"
)

// ssRoutingBody is pricing.generate_model_routing_block(trends={}) for the
// only runtime there is (runtime_env.detect_runtime() == "claude"):
// routing_advisor.ROUTING_TABLES["claude"] and baseline() of each
// significance; trends={} adds no "last 30 days" line.
var ssRoutingBody = strings.Join([]string{
	"## Model & Effort Routing (by Token Optimizer)",
	"For each task pick both a model and an effort level. Effort maps to this platform's thinking budget.",
	"- Easy (typo, rename, format, grep, single-file): haiku at low effort.",
	"- Standard (a bounded feature or fix): sonnet at medium effort.",
	"- Hard (security, migrations, concurrency, architecture): opus at high effort.",
	"- The cheapest models (haiku) and the lowest efforts are for easy work only. Never route a significant task there.",
	"- For a specific task, run: `measure.py route --task \"...\"`.",
}, "\n")

// ssRoutingPins: the Python this step mirrors beyond ssOwnPins /
// postToolNativePins (to be merged into ssPins).
var ssRoutingPins = []struct{ rel, blob string }{
	{"skills/token-optimizer/scripts/_measure/routing_default.py", "1f00f8afe8bfad5598f785155d9928fd8166feb3"},
	{"skills/token-optimizer/scripts/_measure/pricing.py", "f672487a33fa4f9d54217407bcc1b6451b9cc27d"},
	{"skills/token-optimizer/scripts/_measure/structural_ledger.py", "3ea1d2f2dcc36fc9a90243030655e2a8f725e7de"},
	{"skills/token-optimizer/scripts/injection.py", "d63dce91e1cd951aeb1f674b3681ab794bca6bf2"},
	{"skills/token-optimizer/scripts/routing_advisor.py", "deb20f30879193ab0aa2f7624f122290b238107b"},
	{"skills/token-optimizer/scripts/runtime_env.py", "c955e317e4ad7112b06820fedfcffe4454d2cf52"},
}

func init() {
	ssStepRoutingDefault = ssRoutingDefault
}

// ssRoutingDefault is _sub_routing_default.
func ssRoutingDefault(c *ssCtx) {
	p := ssRoutingPlanFor(c)
	if p == nil {
		return
	}
	for _, n := range p.commit(c) {
		c.Print(pyDumps(pyObj{{"systemMessage", n}}, true, false))
	}
}

// ssRoutingPlan is session_start() decided read-only.
type ssRoutingPlan struct {
	snap string

	inject      bool   // _inject_once reaches inject_managed_block
	target      string // global_instruction_file
	hasInjected bool   // routing_injected_at was set
	action      string // "inserted" | "replaced" | "unchanged" ("" with failure)
	failure     string // type(exc).__name__ written to routing_injection_failure
	content     string // the new file text (LF newlines; written in text mode)
	fresh       bool   // the target did not exist: plain write_text, not _write_atomic

	auditMarker bool // _maybe_offer_audit writes the marker (once)
	auditNotice bool // ... and appends the offer
}

// ssRoutingPlanFor decides the step; nil = nothing to do (PYTEST_CURRENT_TEST).
// It may hand off (ptQFail) but never writes.
func ssRoutingPlanFor(c *ssCtx) *ssRoutingPlan {
	if os.Getenv("PYTEST_CURRENT_TEST") != "" {
		return nil
	}
	p := &ssRoutingPlan{snap: c.snap}
	if !ssRoutingEnvDisabled() {
		p.planInject(c)
	}
	// _maybe_offer_audit (nothing the injection writes is read here, so it is
	// decided before the injection commits).
	if _, has := ssReadMarker(c.snap, ssRoutingAuditOffer); !has {
		p.auditMarker = true
		p.auditNotice = !ssRoutingTrimsRecorded(c.snap)
	}
	return p
}

// ssRoutingEnvDisabled is _env_disabled(os.environ).
func ssRoutingEnvDisabled() bool {
	switch strings.ToLower(pyStrip(os.Getenv(ssRoutingEnvFlag))) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// planInject is _inject_once up to its writes.
func (p *ssRoutingPlan) planInject(c *ssCtx) {
	if _, removed := ssReadMarker(c.snap, ssRoutingRemoved); removed {
		return // uninstalled on purpose; never re-add
	}
	// managed_instruction_candidates evaluates Path.cwd(): a vanished cwd
	// raises there, and session_start swallows it (no injection, no marker).
	if _, err := os.Getwd(); err != nil {
		return
	}
	p.inject = true
	p.target = filepath.Join(c.home, "CLAUDE.md")
	injected, has := ssReadMarker(c.snap, ssRoutingInjected)
	p.hasInjected = has
	if !has {
		injected = ssRoutingToday()
	}
	block := ssRoutingOpen + "\n" + ssRoutingBody + "\n<!-- updated " + injected + "T00:00 -->\n" + ssRoutingClose
	p.planBlock(block)
}

// planBlock is injection.inject_managed_block(target, "MODEL_ROUTING", body,
// timestamp=stamp) up to its write. Failures Python records as an exception
// name are reproduced where the name is certain (UnicodeDecodeError); every
// other I/O failure hands off.
func (p *ssRoutingPlan) planBlock(block string) {
	if dir := filepath.Dir(p.target); !isDirFollow(dir) {
		if _, err := os.Stat(dir); err == nil || !os.IsNotExist(err) {
			ptQFail("routing_target_dir") // mkdir(exist_ok=True) raises FileExistsError / OSError
		}
		// missing: created by commit (target.parent.mkdir(parents=True))
	}
	st, err := os.Stat(p.target)
	if err != nil {
		if !os.IsNotExist(err) {
			ptQFail("routing_target_stat")
		}
		p.fresh = true
		p.action = "inserted"
		p.content = block + "\n"
		return
	}
	if st.IsDir() {
		ptQFail("routing_target_dir") // read_text raises PermissionError / IsADirectoryError
	}
	data, err := os.ReadFile(p.target)
	if err != nil {
		ptQFail("routing_target_read")
	}
	if !utf8.Valid(data) {
		p.failure = "UnicodeDecodeError"
		return
	}
	original := ssPyText(data)
	if i := strings.Index(original, ssRoutingOpen); i >= 0 {
		rest := original[i+len(ssRoutingOpen):]
		if j := strings.Index(rest, ssRoutingClose); j >= 0 {
			end := i + len(ssRoutingOpen) + j + len(ssRoutingClose)
			// old_block.strip() == block.strip(): both start with "<" and end with ">".
			if original[i:end] == block {
				p.action = "unchanged"
				return
			}
			p.action = "replaced"
			p.content = original[:i] + block + original[end:]
			return
		}
	}
	p.action = "inserted"
	p.content = strings.TrimRight(original, "\n") + "\n\n" + block + "\n"
}

// commit performs the writes and returns the notices, in session_start order.
func (p *ssRoutingPlan) commit(c *ssCtx) []string {
	var notices []string
	if p.inject {
		notices = p.commitInject(notices)
	}
	if p.auditMarker {
		ssWriteMarkerOnce(p.snap, ssRoutingAuditOffer, ssRoutingToday())
		if p.auditNotice {
			notices = append(notices, ssRoutingAuditText)
		}
	}
	return notices
}

// commitInject is the rest of _inject_once.
func (p *ssRoutingPlan) commitInject(notices []string) []string {
	if p.failure == "" && p.action != "unchanged" {
		if err := os.MkdirAll(filepath.Dir(p.target), 0o777); err != nil {
			ptQFail("routing_target_mkdir")
		}
		if p.fresh {
			if err := os.WriteFile(p.target, []byte(ptQCRLF(p.content)), 0o666); err != nil {
				ptQFail("routing_target_write")
			}
		} else {
			// _write_atomic: filepath.with_suffix(".<pid>.tmp") then os.replace.
			tmp := strings.TrimSuffix(p.target, filepath.Ext(p.target)) + "." + strconv.Itoa(os.Getpid()) + ".tmp"
			if err := os.WriteFile(tmp, []byte(ptQCRLF(p.content)), 0o666); err != nil {
				_ = os.Remove(tmp)
				ptQFail("routing_target_write")
			}
			if err := os.Rename(tmp, p.target); err != nil {
				_ = os.Remove(tmp)
				ptQFail("routing_target_replace")
			}
		}
	}
	if p.failure != "" {
		ssWriteMarker(p.snap, ssRoutingFailure, p.failure)
		return notices
	}
	// _marker_path(f, FAILURE_MARKER).unlink(missing_ok=True); OSError ignored
	// (a directory there raises, it is never removed).
	failure := filepath.Join(p.snap, ssRoutingFailure)
	if st, err := os.Lstat(failure); err == nil && !st.IsDir() {
		_ = os.Remove(failure)
	}
	if !p.hasInjected && !ssRoutingRecordInjection(p.snap) {
		return notices // record_injection raised: session_start swallows it, no notice
	}
	if p.action == "inserted" || p.action == "replaced" {
		notices = append(notices, ssRoutingNotice)
	}
	return notices
}

// ssRoutingRecordInjection is record_injection(f); false = it raised.
func ssRoutingRecordInjection(snap string) bool {
	today := ssRoutingToday()
	injected, hasI := ssReadMarker(snap, ssRoutingInjected)
	removed, hasR := ssReadMarker(snap, ssRoutingRemoved)
	if !hasI || hasR {
		var inj, rem *string
		if hasI {
			inj = &injected
		}
		if hasR {
			rem = &removed
		}
		if !ssRoutingAppendInterval(snap, pyObj{{"injected_at", today}}, inj, rem) {
			return false
		}
	}
	if _, has := ssReadMarker(snap, ssRoutingRemoved); has {
		ssWriteMarker(snap, ssRoutingInjected, today)
	} else {
		ssWriteMarkerOnce(snap, ssRoutingInjected, today)
	}
	removedPath := filepath.Join(snap, ssRoutingRemoved)
	if st, err := os.Lstat(removedPath); err == nil && !st.IsDir() {
		_ = os.Remove(removedPath)
	}
	return true
}

// ssRoutingAppendInterval is _append_interval(directory, event, injected,
// removed) (text-mode appends: CRLF); false = it raised.
func ssRoutingAppendInterval(dir string, event pyObj, injected, removed *string) bool {
	if os.MkdirAll(dir, 0o777) != nil {
		return false
	}
	path := filepath.Join(dir, ssRoutingHistory)
	var lines []string
	if _, err := os.Stat(path); err != nil {
		if !os.IsNotExist(err) {
			return false // Path.exists() re-raises anything but "missing"
		}
		if injected != nil {
			lines = append(lines, pyDumps(pyObj{{"injected_at", *injected}}, true, false))
			if removed != nil {
				lines = append(lines, pyDumps(pyObj{{"removed_at", *removed}}, true, false))
			}
		}
	}
	lines = append(lines, pyDumps(event, true, false))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return false
	}
	_, werr := f.WriteString(strings.Join(lines, "\r\n") + "\r\n")
	cerr := f.Close()
	return werr == nil && cerr == nil
}

// ssRoutingTrimsRecorded is _trims_recorded(f): bool(load_trims(data_dir)),
// True when it raises. The port answers a ledger that is absent, unreadable,
// not UTF-8 (the decode error escapes: True) or holds no JSON line at all; a
// ledger with records hands off.
func ssRoutingTrimsRecorded(snap string) bool {
	data, err := os.ReadFile(filepath.Join(snap, ssRoutingTrimsFile))
	if err != nil {
		return false // _read_jsonl: OSError -> no rows
	}
	if !utf8.Valid(data) {
		return true
	}
	for _, line := range strings.Split(ssPyText(data), "\n") {
		line = pyStrip(line)
		if line == "" {
			continue
		}
		if _, err := pyJSONLoads(line); err != errPyJSONDecode {
			ptQFail("routing_trim_ledger")
		}
	}
	return false
}

// ssRoutingToday is _utc_today().
func ssRoutingToday() string { return time.Now().UTC().Format("2006-01-02") }

// ssPyText is bytes read by open(..., encoding="utf-8") in text mode:
// universal newlines ("\r\n" and "\r" become "\n").
func ssPyText(data []byte) string {
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// ssReadMarker is routing_default._read_marker: the stripped text, or
// (_, false) for None (missing, unreadable, not UTF-8, blank).
func ssReadMarker(snap, name string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(snap, name))
	if err != nil || !utf8.Valid(data) {
		return "", false
	}
	s := pyStrip(ssPyText(data))
	return s, s != ""
}

// ssWriteMarker is _write_marker (overwrite; errors swallowed).
func ssWriteMarker(snap, name, value string) bool {
	if os.MkdirAll(snap, 0o777) != nil {
		return false
	}
	return os.WriteFile(filepath.Join(snap, name), []byte(ptQCRLF(value)), 0o666) == nil
}

// ssWriteMarkerOnce is _write_marker_once (O_EXCL; true when this call created it).
func ssWriteMarkerOnce(snap, name, value string) bool {
	if os.MkdirAll(snap, 0o777) != nil {
		return false
	}
	f, err := os.OpenFile(filepath.Join(snap, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	_, _ = f.WriteString(ptQCRLF(value))
	_ = f.Close()
	return true
}
