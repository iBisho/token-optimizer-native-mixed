package main

// rg_guard.go: PreToolUse re-fetch guard (skills/token-optimizer/scripts/
// refetch_guard.py, hooks.json: `run.py ...refetch_guard.py --quiet` on
// `mcp__.*`) in Go.
//
// The guard prints exactly one JSON line and exits 0:
//
//	{"hookSpecificOutput": {"hookEventName": "PreToolUse"}}           allow
//	... plus permissionDecision "deny" and a reason naming the archived
//	    result's `expand` command                                       deny
//
// and, on a deny, writes one savings_events row (event_type
// tool_archive_refetch_block). The decision is a pure read: the session's
// archive manifest (<snap>/tool-archive/<sid>/manifest.jsonl, newest entries
// first) is searched for an earlier call with the same tool name and
// args_hash (refetch_fingerprint.tool_fingerprint), younger than the window
// (300 s, TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS) and than the
// session's last context reset, whose archive file is still renderable.
//
// What this port does not judge goes to Python with the stdin bytes already
// read (reason in guard-handoffs-<day>.log): a payload that is not a plain
// JSON object, a user live-state list, a manifest entry whose tool_use_id is
// not a plain id, a timestamp in a shape other than ISO-8601 with an offset,
// TOKEN_OPTIMIZER_DEBUG (stderr lines), a changed Python module (rgPins).

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	rgScriptRel     = "skills/token-optimizer/scripts/refetch_guard.py"
	rgStdinCap      = 1_048_576 // refetch_guard._STDIN_MAX_BYTES
	rgManifestLines = 5000      // _MANIFEST_MAX_LINES
	rgEntryMax      = 8 * 1024 * 1024
	rgManifestMax   = 256 << 20 // beyond this the manifest read goes to Python
	rgDefaultWindow = 300       // REFETCH_GUARD_WINDOW_SECONDS
	rgNeutral       = `{"hookSpecificOutput": {"hookEventName": "PreToolUse"}}`
)

// rgPins: the Python modules the guard port mirrors, as git blob ids of their
// LF text. Any other content hands off (TestRgPins fails until the port is
// re-checked and the ids are updated).
var rgPins = []struct{ rel, blob string }{
	{"hooks/module_runner.py", "0a85e520db5d6d152189b570df46176f2eb18162"},
	{"skills/token-optimizer/scripts/refetch_guard.py", "5a24f18680c9d2ba59b711b170e603abebf00a13"},
	{"skills/token-optimizer/scripts/refetch_fingerprint.py", "bf67b45cf3694c0f56eeb50963224cd53a5bf4ea"},
	{"skills/token-optimizer/scripts/hook_io.py", "b26f3b1d2b36828f3d88cefb11b69c9d33a70ee6"},
	{"skills/token-optimizer/scripts/recovery_output.py", "0a2aad26bffddd3dbb5ceec19b44e4e01c6fc69d"},
	{"skills/token-optimizer/scripts/session_store.py", "24f2399759c16e32a94780a3f956f0afd1f117eb"},
	{"skills/token-optimizer/scripts/plugin_env.py", "2c58ced1fb7dff76e3010dfde2fb95cf579912d4"},
	{"skills/token-optimizer/scripts/runtime_env.py", "c955e317e4ad7112b06820fedfcffe4454d2cf52"},
	{"skills/token-optimizer/scripts/archive_result.py", "57c56fa814355ba43d1c70a0149f686bd5fd2ddd"},
}

func rgEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == rgScriptRel && len(scriptArgs) == 1 && scriptArgs[0] == "--quiet"
}

// runGuard replaces the planFast spawn for refetch_guard.py.
func runGuard(interp string, plan hookPlan, _ []string) int {
	now := time.Now()
	if rgSwitchOff("GUARD") {
		return rgPython("guard", "switch_off", interp, plan, nil, now)
	}
	in := rgNativeStdin(rgStdinCap)
	if in == nil {
		return rgPython("guard", "no_stdin", interp, plan, nil, now)
	}
	ptPluginRoot = plan.root
	ptWhy = ""
	switch {
	case !in.eof:
		return rgPython("guard", "stdin", interp, plan, in, now)
	case !pinsMatch(plan.root, rgPins):
		return rgPython("guard", "pins", interp, plan, in, now)
	}
	if rgSafe(func() bool { return rgNativeTo(in.buf, now, ptTextStdout(os.Stdout)) }) {
		hookTrace("guard-native")
		return 0
	}
	return rgPython("guard", ptHandOffReason("plan"), interp, plan, in, now)
}

// rgNativeTo answers one payload; false = hand off (nothing was written).
func rgNativeTo(data []byte, now time.Time, stdout io.Writer) bool {
	d, ok := rgDecide(data, now)
	if !ok {
		return false
	}
	if !d.deny {
		_, _ = io.WriteString(stdout, rgNeutral+"\n")
		return true
	}
	if d.tokens > 0 {
		ptLogSavingsEvent(d.snap, "tool_archive_refetch_block", d.tokens, d.sid,
			"blocked re-fetch of "+d.tool+" (archived "+d.id+")", d.cost)
	}
	reason := "Token Optimizer: this exact " + d.tool + " call already ran and its full result is " +
		"archived on disk (id " + d.id + ") — re-fetching would re-inflate context with data " +
		"you already have. Do NOT call " + d.tool + " again. Read the saved result by running this " +
		"in Bash:\n    " + d.expand
	out := pyDumps(pyObj{{"hookSpecificOutput", pyObj{
		{"hookEventName", "PreToolUse"},
		{"permissionDecision", "deny"},
		{"permissionDecisionReason", reason},
	}}}, true, false)
	_, _ = io.WriteString(stdout, out+"\n")
	return true
}

// rgDecision is the guard's verdict for one payload.
type rgDecision struct {
	deny   bool
	id     string
	tokens int64
	sid    string // the payload's session_id (savings_events.session_id)
	tool   string
	snap   string
	cost   float64
	expand string
}

func rgDebugOn() bool {
	switch strings.ToLower(pyStrip(os.Getenv("TOKEN_OPTIMIZER_DEBUG"))) {
	case "", "0", "false", "no":
		return false
	}
	return true
}

var rgIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// rgDecide is refetch_guard.refetch_guard() up to its output; ok=false hands
// off.
func rgDecide(data []byte, now time.Time) (*rgDecision, bool) {
	allow := &rgDecision{}
	if rgDebugOn() {
		ptHandOff("debug")
		return nil, false
	}
	in, ok := ptParsePayload(data)
	if !ok {
		ptHandOff("payload")
		return nil, false
	}
	if len(in) == 0 {
		return allow, true // `if not hook_input`
	}
	tool, exact := rgTruthyStr(in["tool_name"])
	if !exact {
		ptHandOff("payload")
		return nil, false
	}
	// Only MCP tools loop this way; live-state and recovery tools never block.
	if !strings.Contains(tool, "__") {
		return allow, true
	}
	if !ptLocalHost() {
		ptHandOff("not_local")
		return nil, false
	}
	live, ok := ptLiveState(tool)
	if !ok {
		return nil, false
	}
	if live || ptIsRecoveryTool(tool) {
		return allow, true
	}
	var toolInput any = map[string]any{}
	if v, present := in["tool_input"]; present {
		toolInput = v
	}
	if rgHugeInt(data) {
		ptHandOff("payload")
		return nil, false
	}
	fp := ptToolFingerprint(tool, toolInput)
	sidv := in["session_id"]
	if !pyTruthy(sidv) {
		return allow, true
	}
	sid, isStr := sidv.(string)
	if !isStr || pyStrip(sid) == "" {
		return allow, true // `.strip()` of a non-str raises inside the try: allowed
	}
	if !rgIDRe.MatchString(sid) {
		return allow, true // sanitize_sid gives a random fallback dir that cannot exist
	}
	snap, ok := ptSnapshotDir()
	if !ok {
		ptHandOff("snap_dir")
		return nil, false
	}
	archiveDir := filepath.Join(snap, "tool-archive", sid)
	manifest := filepath.Join(archiveDir, "manifest.jsonl")
	if len(manifest) >= 240 {
		ptHandOff("long_path")
		return nil, false
	}
	st, err := os.Lstat(manifest)
	if err != nil {
		if os.IsNotExist(err) {
			return allow, true
		}
		ptHandOff("manifest_stat")
		return nil, false
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return allow, true // is_symlink()
	}
	if !st.Mode().IsRegular() {
		if st.IsDir() {
			return allow, true // is_file() is False
		}
		ptHandOff("manifest_irregular")
		return nil, false
	}
	entries, verdict := rgReadManifestTail(manifest, st.Size())
	switch verdict {
	case rgReadUnsure:
		return nil, false
	case rgReadRaises:
		return allow, true
	}
	resetAt, ok := rgContextResetAt(archiveDir)
	if !ok {
		return nil, false
	}
	window, ok := rgWindowSeconds()
	if !ok {
		return nil, false
	}
	nowS := float64(now.UnixNano()) / 1e9
	for i := len(entries) - 1; i >= 0; i-- {
		entry, isObj := entries[i].(pyObj)
		if !isObj {
			return allow, true // entry.get(...) raises AttributeError: the lookup gives up
		}
		if et, _ := pyObjGet(entry, "tool_name"); et != tool {
			continue
		}
		if eh, _ := pyObjGet(entry, "args_hash"); eh != fp {
			continue
		}
		tsv, _ := pyObjGet(entry, "timestamp")
		within, tsStatus := rgWithinWindow(tsv, nowS, resetAt, window)
		if tsStatus == rgUnsure {
			ptHandOff("timestamp")
			return nil, false
		}
		if !within {
			return allow, true // the newest match is too old: so is every older one
		}
		idv, _ := pyObjGet(entry, "tool_use_id")
		if !rgTruthy(idv) {
			continue
		}
		id, isStr := idv.(string)
		if !isStr || !rgIDRe.MatchString(id) {
			ptHandOff("tool_use_id")
			return nil, false
		}
		renderable, ok := rgEntryRenderable(archiveDir, id)
		if !ok {
			return nil, false
		}
		if !renderable {
			continue
		}
		tokensv, _ := pyObjGet(entry, "tokens_est")
		tokens, verdict := rgTokens(tokensv)
		switch verdict {
		case rgReadUnsure:
			ptHandOff("tokens_est")
			return nil, false
		case rgReadRaises:
			return allow, true // int(...) raised: caught by the lookup's except
		}
		d := &rgDecision{deny: true, id: id, tokens: tokens, sid: sid, tool: tool, snap: snap}
		if tokens > 0 {
			if d.cost, ok = ptSavingsCostPerMtok(); !ok {
				ptHandOff("cost")
				return nil, false
			}
		}
		if d.expand, ok = ptExpandCommand(id); !ok {
			ptHandOff("expand_path")
			return nil, false
		}
		return d, true
	}
	return allow, true
}

// rgTruthyStr is `value or ""` for a hook field that must be a str: exact is
// false when it is truthy and not a str (the guard's `in` tests would then
// raise or search a container).
func rgTruthyStr(v any) (string, bool) {
	if !pyTruthy(v) {
		return "", true
	}
	s, ok := v.(string)
	return s, ok
}

// rgHugeInt: an integer literal of 4300+ digits (json.loads raises).
func rgHugeInt(b []byte) bool {
	run := 0
	for _, c := range b {
		if c >= '0' && c <= '9' {
			run++
			if run >= 4300 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

// rgTruthy is bool(v) for a value pyJSONLoads built.
func rgTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		return pyTruthy(x)
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case pyObj:
		return len(x) > 0
	}
	return true
}

// ---- manifest ---------------------------------------------------------------------

const (
	rgReadOK     = iota
	rgReadRaises // Python raises inside the lookup: the guard allows
	rgReadUnsure // this port cannot tell: hand off
)

// rgReadManifestTail is _read_manifest_tail: the newest <= 5000 non-empty
// stripped lines, parsed with json.loads. A line that is not JSON is dropped
// (the same exceptions Python swallows); lines are parsed lazily, so only the
// shapes that matter are judged, newest last.
func rgReadManifestTail(path string, size int64) ([]any, int) {
	if size > rgManifestMax {
		ptHandOff("manifest_big")
		return nil, rgReadUnsure
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, rgReadRaises
		}
		ptHandOff("manifest_read")
		return nil, rgReadUnsure
	}
	if !utf8.Valid(data) {
		return nil, rgReadRaises // UnicodeDecodeError while iterating the file
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	var lines []string
	for _, ln := range strings.Split(text, "\n") {
		ln = pyStrip(ln)
		if ln != "" {
			lines = append(lines, ln)
		}
	}
	if len(lines) > rgManifestLines {
		lines = lines[len(lines)-rgManifestLines:]
	}
	out := make([]any, 0, len(lines))
	for _, ln := range lines {
		v, err := pyJSONLoads(ln)
		switch err {
		case nil:
			out = append(out, v)
		case errPyJSONUnsure:
			ptHandOff("manifest_json")
			return nil, rgReadUnsure
		}
	}
	return out, rgReadOK
}

// rgContextResetAt is session_store.context_reset_at for an id that passed
// rgIDRe: the epoch in <archive dir>/context_reset_at, 0 when missing or not a
// number.
func rgContextResetAt(archiveDir string) (float64, bool) {
	p := filepath.Join(archiveDir, "context_reset_at")
	st, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, true
		}
		ptHandOff("reset_marker")
		return 0, false
	}
	if st.IsDir() {
		return 0, true // read_text raises OSError
	}
	if !st.Mode().IsRegular() || st.Size() > 4096 {
		ptHandOff("reset_marker")
		return 0, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return 0, true
	}
	if !utf8.Valid(raw) {
		return 0, true // UnicodeDecodeError is a ValueError
	}
	s := pyStrip(string(raw))
	for _, r := range s {
		if r > 0x7e {
			ptHandOff("reset_marker")
			return 0, false
		}
	}
	if ptCostRe.MatchString(s) {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			if ne, isNum := err.(*strconv.NumError); !isNum || ne.Err != strconv.ErrRange {
				ptHandOff("reset_marker")
				return 0, false
			}
		}
		return f, true
	}
	low := strings.ToLower(s)
	if strings.Contains(low, "inf") || strings.Contains(low, "nan") || strings.Contains(low, "_") {
		ptHandOff("reset_marker")
		return 0, false
	}
	return 0, true // float() raises ValueError
}

// rgWindowSeconds is _guard_window_seconds.
func rgWindowSeconds() (float64, bool) {
	raw := pyStrip(os.Getenv("TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS"))
	if raw == "" {
		return rgDefaultWindow, true
	}
	n, ok := pyParseIntStr(raw)
	if !ok {
		// int() of a non-number is a ValueError (the default), but a non-ASCII
		// digit string is a number to Python: only a plain ASCII text is judged.
		for _, r := range raw {
			if r > 0x7e {
				ptHandOff("window_env")
				return 0, false
			}
		}
		return rgDefaultWindow, true
	}
	return float64(max(0, n)), true
}

const (
	rgTSOK = iota
	rgTSInvalid
	rgUnsure
)

// rgWithinWindow is _within_window; the status is rgUnsure when
// datetime.fromisoformat's verdict is not certain.
func rgWithinWindow(ts any, now, resetAt, window float64) (bool, int) {
	s, ok := rgStr(ts)
	if !ok {
		return false, rgUnsure
	}
	epoch, st := rgISOEpoch(s)
	switch st {
	case rgTSInvalid:
		return false, rgTSOK
	case rgUnsure:
		return false, rgUnsure
	}
	if epoch <= resetAt {
		return false, rgTSOK
	}
	d := now - epoch
	return d >= 0 && d <= window, rgTSOK
}

// rgStr is str(v) for the timestamp field; ok=false for a container.
func rgStr(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "None", true
	case bool:
		if x {
			return "True", true
		}
		return "False", true
	case string:
		return x, true
	case json.Number:
		if pyNumberIsInt(x) {
			return pyIntRepr(x), true
		}
		return pyFloatStr(pyFloatOf(x)), true
	}
	return "", false
}

// rgISOEpoch is datetime.fromisoformat(s).timestamp() for
// "YYYY-MM-DD[T ]HH:MM:SS[.f{1,6}](Z|+HH:MM|-HH:MM)" (what the archive writer
// emits); rgTSInvalid where Python certainly raises ValueError, rgUnsure for
// every other shape (Python 3.11+ accepts many forms; a naive value is local
// time).
func rgISOEpoch(s string) (float64, int) {
	if len(s) < 7 {
		return 0, rgTSInvalid // the shortest accepted form is YYYYMMDD / YYYY-Www
	}
	if len(s) < 20 || s[4] != '-' || s[7] != '-' || (s[10] != 'T' && s[10] != ' ') || s[13] != ':' || s[16] != ':' {
		return 0, rgUnsure
	}
	var f [6]int
	for k, pos := range []int{0, 5, 8, 11, 14, 17} {
		n := 2
		if k == 0 {
			n = 4
		}
		v, ok := ptQDigits(s, pos, n)
		if !ok {
			return 0, rgUnsure
		}
		f[k] = v
	}
	y, mo, d, h, mi, sec := f[0], f[1], f[2], f[3], f[4], f[5]
	i := 19
	frac := 0
	if s[i] == '.' {
		n := 0
		for i+1+n < len(s) && s[i+1+n] >= '0' && s[i+1+n] <= '9' {
			n++
		}
		if n < 1 || n > 6 {
			return 0, rgUnsure
		}
		frac, _ = ptQDigits(s, i+1, n)
		for range 6 - n {
			frac *= 10
		}
		i += 1 + n
	}
	rest := s[i:]
	off := 0
	switch {
	case rest == "Z":
	case len(rest) == 6 && (rest[0] == '+' || rest[0] == '-') && rest[3] == ':':
		hh, ok1 := ptQDigits(rest, 1, 2)
		mm, ok2 := ptQDigits(rest, 4, 2)
		if !ok1 || !ok2 || hh > 23 || mm > 59 {
			return 0, rgUnsure
		}
		off = hh*3600 + mm*60
		if rest[0] == '-' {
			off = -off
		}
	default:
		return 0, rgUnsure // naive (local time), seconds in the offset, ...
	}
	if h > 23 || mi > 59 || sec > 59 {
		return 0, rgUnsure
	}
	if y < 1 || mo < 1 || mo > 12 || d < 1 || d > 31 {
		return 0, rgTSInvalid
	}
	wall := time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC)
	if wall.Day() != d {
		return 0, rgTSInvalid
	}
	us := wall.Unix()*1_000_000 + int64(frac) - int64(off)*1_000_000
	if us >= pyExactInt || us <= -pyExactInt {
		return 0, rgUnsure
	}
	return float64(us) / 1e6, rgTSOK
}

// rgEntryRenderable is _entry_is_renderable for a plain id.
func rgEntryRenderable(archiveDir, id string) (bool, bool) {
	p := filepath.Join(archiveDir, id+".json")
	st, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return false, true
		}
		ptHandOff("entry_stat")
		return false, false
	}
	if st.Mode()&os.ModeSymlink != 0 || st.IsDir() {
		return false, true
	}
	if !st.Mode().IsRegular() {
		ptHandOff("entry_irregular")
		return false, false
	}
	if st.Size() > rgEntryMax {
		ptHandOff("entry_big")
		return false, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return false, true
	}
	if len(raw) == 0 {
		return false, true
	}
	// json.loads(bytes) sniffs a BOM and UTF-16/32 by the NUL pattern.
	if raw[0] == 0 || (len(raw) > 1 && raw[1] == 0) || (len(raw) > 1 && (raw[0] == 0xFF || raw[0] == 0xFE)) ||
		(len(raw) > 2 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF) {
		ptHandOff("entry_encoding")
		return false, false
	}
	if !utf8.Valid(raw) {
		for i := 0; i+1 < len(raw); i++ {
			if raw[i] == 0xED && raw[i+1] >= 0xA0 {
				ptHandOff("entry_surrogate") // surrogatepass decodes it
				return false, false
			}
		}
		return false, true // UnicodeDecodeError
	}
	v, err := pyJSONLoads(string(raw))
	if err == errPyJSONUnsure {
		ptHandOff("entry_json")
		return false, false
	}
	if err != nil {
		return false, true
	}
	obj, isObj := v.(pyObj)
	if !isObj {
		return false, true
	}
	resp, _ := pyObjGet(obj, "response")
	s, isStr := resp.(string)
	return isStr && s != "", true
}

// rgTokens is int(entry.get("tokens_est") or 0).
func rgTokens(v any) (int64, int) {
	if !rgTruthy(v) {
		return 0, rgReadOK
	}
	switch x := v.(type) {
	case bool:
		return 1, rgReadOK
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				return 0, rgReadUnsure
			}
			return n, rgReadOK
		}
		f := pyFloatOf(x)
		if f != f || f > 9.2e18 || f < -9.2e18 {
			if f != f || f > 1e300 || f < -1e300 {
				return 0, rgReadRaises // int(nan) / int(inf)
			}
			return 0, rgReadUnsure
		}
		return int64(f), rgReadOK
	case float64:
		return 0, rgReadRaises // NaN / Infinity
	case string:
		n, ok := pyParseIntStr(x)
		if !ok {
			return 0, rgReadUnsure
		}
		return n, rgReadOK
	}
	return 0, rgReadRaises // int([...]) / int({...}): TypeError
}
