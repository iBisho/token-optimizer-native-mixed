package main

// toidx hook, PostToolUse: the front door answers the PostToolUse and
// PostToolUseFailure events (both run hooks/posttooluse_runner.py) itself
// when the runner would certainly do nothing: exit 0, no output, no writes.
// Everything else goes to the runner exactly as before, with the stdin bytes
// toidx read handed over unchanged (see native/README.md, "Hook front door").
//
// What the runner does nothing for (posttooluse_runner.main, hook_fastpath):
//
//   - PostToolUse whose tool name none of the runner's own matchers find
//     (re.search of Bash, PowerShell, Read, Glob, Grep, Agent, Edit, Write,
//     mcp__), so only the quality-cache throttle tick is pending, and that
//     tick is not due: no session id, or no quality-cache-<sid>.json, or one
//     written less than 120 s ago (hook_fastpath.skip_posttooluse).
//   - PostToolUseFailure that is not a Bash/PowerShell "Exit code N" error
//     with a command (_handle_post_tool_use_failure returns early).
//
// Every Bash, Read, Edit, ... call reaches context_intel (an activity row in
// the session store) and often archive_result, bash_compress (thrash guard,
// coverage row) or read_cache. Those calls go to pt_run.go next, which runs
// the whole runner in Go when every handler the payload needs is ported
// (pt_*.go, posttool-spec in native/README.md) and hands off otherwise: large
// results (archive, MCP/Grep replacement), Bash output of 100+ characters
// (compression), read-cache refreshes and due quality ticks stay in Python.
//
// Exactness: the decision is made only on a payload read to EOF, at most
// postToolAnswerCap bytes, valid UTF-8 that encoding/json accepts as an
// object (duplicate keys: the last wins, as in json.loads). Whatever Python
// could read differently (NaN, deep nesting, huge integers) either makes
// encoding/json fail, so toidx hands off, or makes Python see {}, which is a
// no-op as well. The runner, hook_fastpath and hook_io must be the versions
// this port mirrors (postToolPins), else toidx hands off.

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	postToolRunnerRel = "hooks/posttooluse_runner.py"
	// Larger payloads are streamed to Python without a decision.
	postToolAnswerCap = 1 << 20
	// hook_io._STDIN_TIMEOUT and _STDIN_TOTAL_CAP: no EOF by then, hand off.
	hookStdinSilence = 500 * time.Millisecond
	hookStdinTotal   = 5 * time.Second
	// hook_fastpath._QUALITY_THROTTLE_S. Python checks a little later than
	// toidx would; a cache this close to due goes to Python.
	qualityThrottleS = 120.0
	qualityMarginS   = 15.0
)

// postToolPins: the Python sources postToolNoOp mirrors, as git blob ids of
// their LF text. Any other content: hand off. TestPostToolPins fails when the
// repo's copies change; re-check the port, then update the ids.
var postToolPins = []struct{ rel, blob string }{
	{"hooks/posttooluse_runner.py", "dde4383e24158d88525503efe2cd465ab35d5ff4"},
	{"skills/token-optimizer/scripts/hook_fastpath.py", "46dca6774f7728a7af296b7def38e9b7e39a07f2"},
	{"skills/token-optimizer/scripts/hook_io.py", "b26f3b1d2b36828f3d88cefb11b69c9d33a70ee6"},
}

// postToolHandlerNames: every tool name one of the runner's matchers finds
// with re.search (MultiEdit and NotebookEdit contain Edit; "mcp__.*" is a
// substring test for mcp__).
var postToolHandlerNames = []string{"Bash", "PowerShell", "Read", "Glob", "Grep", "Agent", "Edit", "Write", "mcp__"}

// Session ids that are one plain file-name part on every platform.
var safeSessionID = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,127}$`)

func postToolEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == postToolRunnerRel && len(scriptArgs) == 0
}

// runPostTool replaces the planFast spawn for hooks/posttooluse_runner.py.
func runPostTool(interp string, plan hookPlan) int {
	stdin := hookStdin()
	if stdin == nil || os.Getenv("TOKEN_OPTIMIZER_NATIVE_POSTTOOL") == "0" {
		if _, err := spawnWait(interp, plan.args, plan.env, 120); err != nil {
			return hookNotHandled
		}
		return 0
	}
	in := readHookInput(stdin, postToolAnswerCap, hookStdinSilence, hookStdinTotal)
	if in.eof && postToolNoOp(in.buf, time.Now()) && postToolPinsMatch(plan.root) {
		hookTrace("posttool")
		return 0
	}
	// The whole runner in Go (pt_run.go) when every handler the payload needs
	// is ported and every ported Python module is the version it mirrors.
	ptPluginRoot = plan.root
	ptInterp = interp
	now := time.Now()
	switch {
	case !in.eof:
		ptRecordHandOff("stdin", now) // over 1 MiB, or no EOF in time
	case !pinsMatch(plan.root, postToolNativePins):
		ptRecordHandOff("pins", now)
	case ptNative(in.buf, now):
		hookTrace("posttool-native")
		return 0
	default:
		ptRecordHandOff(ptHandOffReason("plan"), now)
	}
	if _, err := spawnWaitFed(interp, plan.args, plan.env, 120, in.feed); err != nil {
		// Never started. stdin is consumed, so the launcher's own path will
		// read an empty payload (a no-op); it also re-records the interpreter.
		return hookNotHandled
	}
	return 0
}

// ---- stdin --------------------------------------------------------------------

// hookInput is what toidx read of its stdin before deciding.
type hookInput struct {
	buf  []byte
	eof  bool          // buf is the whole stream
	more <-chan []byte // the rest of the stream, when !eof
}

// readHookInput reads f until EOF, more than capBytes, silence or total.
// A reader goroutine keeps going afterwards; feed forwards what it reads.
func readHookInput(f *os.File, capBytes int, silence, total time.Duration) *hookInput {
	ch := make(chan []byte, 8)
	var readErr error
	go func() {
		defer close(ch)
		for {
			b := make([]byte, 64<<10)
			n, err := f.Read(b)
			if n > 0 {
				ch <- b[:n]
			}
			if err != nil {
				readErr = err
				return
			}
		}
	}()
	in := &hookInput{more: ch}
	deadline := time.Now().Add(total)
	timer := time.NewTimer(silence)
	defer timer.Stop()
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				in.eof = stdinEOF(readErr) // read after close: no race
				return in
			}
			in.buf = append(in.buf, c...)
			wait := time.Until(deadline)
			if len(in.buf) > capBytes || wait <= 0 {
				return in
			}
			timer.Reset(min(wait, silence)) // Go 1.23+ timers: no stale tick
		case <-timer.C:
			return in
		}
	}
}

// feed writes the stream to the child's stdin: what was read, then the rest.
func (in *hookInput) feed(w io.WriteCloser) {
	defer w.Close()
	// Never a zero-length write: a pipe reader can take one for EOF.
	if len(in.buf) > 0 {
		if _, err := w.Write(in.buf); err != nil {
			return
		}
	}
	if in.eof {
		return
	}
	for c := range in.more {
		if _, err := w.Write(c); err != nil {
			return
		}
	}
}

// ---- the decision ----------------------------------------------------------------

// postToolNoOp reports whether posttooluse_runner.main, given stdin data,
// certainly exits 0 having printed and written nothing. false = not sure.
func postToolNoOp(data []byte, now time.Time) bool {
	// hook_fastpath never skips with the coverage funnel on.
	if os.Getenv("TOKEN_OPTIMIZER_COVERAGE_FUNNEL") != "" {
		return false
	}
	in, ok := parseHookPayload(data)
	if !ok {
		return false
	}
	if raw, present := in["hook_event_name"]; present {
		s, isStr, ok := jsonString(raw)
		if !ok {
			return false
		}
		if isStr && s == "PostToolUseFailure" {
			return postToolFailureNoOp(in)
		}
	}
	tool, exact := pyStrOr(in, "tool_name")
	if !exact {
		return false
	}
	for _, name := range postToolHandlerNames {
		if strings.Contains(tool, name) {
			return false
		}
	}
	sid, exact := pyStrOr(in, "session_id")
	return exact && qualityTickIdle(sid, now)
}

// postToolFailureNoOp: _handle_post_tool_use_failure returns before the
// thrash guard.
func postToolFailureNoOp(in map[string]json.RawMessage) bool {
	// str() of a non-string is a repr: never "Bash", never "Exit code ...".
	tool, exact := pyStrOr(in, "tool_name")
	if !exact || (tool != "Bash" && tool != "PowerShell") {
		return true
	}
	msg, exact := pyStrOr(in, "error")
	if !exact || !strings.HasPrefix(msg, "Exit code ") {
		return true // _FAILURE_ERROR_RE cannot match
	}
	raw, present := in["tool_input"]
	if !present {
		return true
	}
	if t := bytes.TrimLeft(raw, " \t\r\n"); len(t) > 0 && t[0] == '{' {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return false
		}
		cmd, exact := pyStrOr(obj, "command")
		return exact && cmd == ""
	}
	// A falsy value becomes {} (no command); a truthy non-dict raises
	// AttributeError on .get, which the handler swallows.
	_, ok := decodeJSONValue(raw)
	return ok
}

// parseHookPayload is hook_io.read_stdin_hook_input's parse, for payloads
// this port reads exactly as json.loads would: ok=false otherwise (and for a
// non-object, where Python warns on stderr).
func parseHookPayload(data []byte) (map[string]json.RawMessage, bool) {
	if len(data) == 0 {
		return map[string]json.RawMessage{}, true // `if not data: return {}`
	}
	if !utf8.Valid(data) {
		return nil, false
	}
	if t := bytes.TrimLeft(data, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

func decodeJSONValue(raw json.RawMessage) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false
	}
	return v, true
}

// jsonString decodes raw when it is a JSON string.
func jsonString(raw json.RawMessage) (s string, isStr, ok bool) {
	t := bytes.TrimLeft(raw, " \t\r\n")
	if len(t) == 0 || t[0] != '"' {
		return "", false, true
	}
	if json.Unmarshal(t, &s) != nil {
		return "", false, false
	}
	return s, true, true
}

// pyStrOr is str(d.get(key) or ""): exact=false when the value is a truthy
// non-string (its str() is a repr this port does not build).
func pyStrOr(m map[string]json.RawMessage, key string) (string, bool) {
	raw, present := m[key]
	if !present {
		return "", true
	}
	v, ok := decodeJSONValue(raw)
	if !ok {
		return "", false
	}
	if s, isStr := v.(string); isStr {
		return s, true
	}
	if !pyTruthy(v) {
		return "", true
	}
	return "", false
}

// pyHome is Path.home() as far as this port follows it.
func pyHome() string {
	if runtime.GOOS == "windows" {
		return os.Getenv("USERPROFILE")
	}
	return os.Getenv("HOME")
}

// qualityTickIdle: hook_fastpath._quality_throttle_due(sid,
// _resolve_snapshot_dir()) is certainly False (no tick due).
func qualityTickIdle(sessionID string, now time.Time) bool {
	if sessionID == "" {
		return true
	}
	if !safeSessionID.MatchString(sessionID) {
		return false
	}
	dir := pyStrip(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR"))
	if dir == "" {
		dir = pyStrip(os.Getenv("CLAUDE_PLUGIN_DATA"))
	}
	if dir == "" {
		dir = pyStrip(os.Getenv("TOKEN_OPTIMIZER_PLUGIN_DATA"))
	}
	if dir == "" {
		home := pyHome()
		if home == "" {
			return false
		}
		dir = filepath.Join(home, ".claude", "token-optimizer")
	}
	// UNC and device paths, relative paths and long paths: let Python decide.
	if !filepath.IsAbs(dir) || strings.HasPrefix(dir, `\\`) || strings.HasPrefix(dir, "//") {
		return false
	}
	p := filepath.Join(dir, "quality-cache-"+sessionID+".json")
	if len(p) >= 240 {
		return false
	}
	st, err := os.Stat(p)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist) // is_file() is False
	}
	if st.IsDir() {
		return true
	}
	if !st.Mode().IsRegular() {
		return false
	}
	return now.Sub(st.ModTime()).Seconds() < qualityThrottleS-qualityMarginS
}

// ---- pins ----------------------------------------------------------------------

func gitBlobID(data []byte) string {
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// postToolNativePins: one pin per Python module the native runner
// (pt_*.go) reproduces, as git blob ids of their LF text. A change to any of
// them (an upstream merge, a local fix) makes toidx hand every PostToolUse
// call to Python until the port is checked against the new code and the id
// updated (TestPostToolNativePins fails meanwhile).
var postToolNativePins = []struct{ rel, blob string }{
	{"hooks/posttooluse_runner.py", "dde4383e24158d88525503efe2cd465ab35d5ff4"},
	{"hooks/module_runner.py", "0a85e520db5d6d152189b570df46176f2eb18162"},
	{"skills/token-optimizer/scripts/hook_io.py", "b26f3b1d2b36828f3d88cefb11b69c9d33a70ee6"},
	{"skills/token-optimizer/scripts/hook_fastpath.py", "46dca6774f7728a7af296b7def38e9b7e39a07f2"},
	{"skills/token-optimizer/scripts/hook_runtime.py", "165a2b2f307061db2637ea87cbfe34124e8163d1"},
	{"skills/token-optimizer/scripts/context_intel.py", "1a40bd0998a745f70802e472d01e4298cfd7d55f"},
	{"skills/token-optimizer/scripts/activity_tracker.py", "8be499561e6a7581954db7a900c3bd3cd01c9bd1"},
	{"skills/token-optimizer/scripts/session_store.py", "24f2399759c16e32a94780a3f956f0afd1f117eb"},
	{"skills/token-optimizer/scripts/session_store_guard.py", "07805f96d77d565730ce17c64d0ec612c5283bda"},
	{"skills/token-optimizer/scripts/_measure/session_store_spool.py", "d3959a6686b8ca83ce06bafe59502c349a977b42"},
	{"skills/token-optimizer/scripts/archive_result.py", "57c56fa814355ba43d1c70a0149f686bd5fd2ddd"},
	{"skills/token-optimizer/scripts/recovery_output.py", "0a2aad26bffddd3dbb5ceec19b44e4e01c6fc69d"},
	{"skills/token-optimizer/scripts/read_cache.py", "83d1e306170737d99cac756798bc8960828d96f0"},
	{"skills/token-optimizer/scripts/reset_epoch.py", "88f91c24794995d4b7a48097bfc7143c4a2205c8"},
	{"skills/token-optimizer/scripts/delta_diff.py", "f02cf83135fb5c42ab156076adaf71e8319e7333"},
	{"skills/token-optimizer/scripts/thrash_guard.py", "fed41578f61e0b1d0f5151e19bb86ab3476c180e"},
	{"skills/token-optimizer/scripts/bash_compress_hook.py", "cdfd70a5efdbe63030d4f4cb3870163306df8338"},
	{"skills/token-optimizer/scripts/bash_compress.py", "29e2f1a58b47cce9b990626d6fbd81ec8dda3700"},
	{"skills/token-optimizer/scripts/coverage_funnel.py", "1fe071c438a2386824dd65c6a535f173cf7af631"},
	{"skills/token-optimizer/scripts/quality_cache_gate.py", "718d631c9e2ac1f954a7f8eb383e41d16df8ab32"},
	{"skills/token-optimizer/scripts/credential_patterns.py", "371c777a094966e8037d52f71fb344feea923bdd"},
	{"skills/token-optimizer/scripts/credential_url_patterns.py", "2bfdae5013612a4503028aab92c56fcafc009515"},
	{"skills/token-optimizer/scripts/plugin_env.py", "2c58ced1fb7dff76e3010dfde2fb95cf579912d4"},
	{"skills/token-optimizer/scripts/runtime_env.py", "c955e317e4ad7112b06820fedfcffe4454d2cf52"},
	{"skills/token-optimizer/scripts/token_estimate.py", "da7b72a1d1cadaca1fc1a7e726d79b60ea3c7ff9"},
	{"skills/token-optimizer/scripts/structure_map.py", "08487422d10b583c2bc05b2334df5b19c168a5d8"},
	{"skills/token-optimizer/scripts/compression_log.py", "099968267479c3a1d5126184128fb13d46d40e16"},
	{"skills/token-optimizer/scripts/refetch_fingerprint.py", "bf67b45cf3694c0f56eeb50963224cd53a5bf4ea"},
	{"skills/token-optimizer/scripts/pipe_file_compress.py", "4a311d2aa43f8a1d0543fd16f6faad0d9c502054"},
	{"skills/token-optimizer/scripts/large_output_policy.py", "0722f6b18bde49c84dfdcd2dba2f386d1515416c"},
	{"skills/token-optimizer/scripts/post_run_classify.py", "1b24d609e9ca45f3f34e3b45af2347910cded949"},
	{"skills/token-optimizer/scripts/build_output_compress.py", "dd8ef937af4052583a5ec9e74b25506cfd9148ac"},
	{"skills/token-optimizer/scripts/command_compress_extra.py", "f7b99c6533785410d7ecb755cbb5353c4796b915"},
	{"skills/token-optimizer/scripts/command_filters.py", "c2ab50683aa61d45c7efff140ecf1defa0c37361"},
	{"skills/token-optimizer/scripts/pipeline_analyzer.py", "c81c29d230889a1617ff903719cbcfbc26becee8"},
	{"skills/token-optimizer/scripts/visibility_rule.py", "b27a28f48d9e385e435c78ae7709a49c04499525"},
	{"skills/token-optimizer/scripts/preserved_reinject.py", "64869fc12e4c52f2e85c1d8765d2c71cf8804c39"},
	{"skills/token-optimizer/scripts/emit_safety_gate.py", "a771c8345e95b3d1e6bed03296147b95a14d1448"},
	{"skills/token-optimizer/scripts/go_cargo_test_compress.py", "3061f52b02c86196800cc4542fd1131293e8bbcf"},
	{"skills/token-optimizer/scripts/bash_search_results.py", "392beac546beb86ba438dcc0656c3e4cde416aa0"},
	{"skills/token-optimizer/scripts/builtin_tool_compress.py", "2e4daedf3c9505fee85c2839a8d605efba01e03d"},
	{"skills/token-optimizer/scripts/archive_verify.py", "f952e749b82ddbbf475ebfee8cb6bc94f739cc7a"},
	{"skills/token-optimizer/scripts/_measure/mcp_archive_tripwire.py", "ca7792cfa0ca112ad4de14756d42ce8e1dc2243b"},
	{"skills/token-optimizer/scripts/compact_markers.py", "1af56a569ea002ac1cd3c360a51965e7a54f4488"},
	// The due quality tick (pt_quality_*.go).
	{"skills/token-optimizer/scripts/_measure/audit.py", "da44e652744ba8d3b767bf92b92b6c0723fef12c"},
	{"skills/token-optimizer/scripts/_measure/cache_policy.py", "8a9f62e77d7926d92e6c6e93388673714bde341c"},
	{"skills/token-optimizer/scripts/_measure/checkpoint_direction.py", "82b04e92cb6b8c7c69f3e3cf20d9728c2c44c6ea"},
	{"skills/token-optimizer/scripts/_measure/checkpoint_retention.py", "fab8d112085046eb36de12f86b5d369f1e0a03e3"},
	{"skills/token-optimizer/scripts/_measure/config_cache.py", "643bcd75ff028338c5523b7b2023e3aa6c035550"},
	{"skills/token-optimizer/scripts/_measure/continuity.py", "85749485f5c1c0a72988b2843f84d2a25fdc45e7"},
	{"skills/token-optimizer/scripts/_measure/daemon.py", "983e0616c8536799921205b68e3820ef6ccd48e4"},
	{"skills/token-optimizer/scripts/_measure/lifecycle.py", "df1c57617dcde9f5234f49108fd72a1671bb4ce0"},
	{"skills/token-optimizer/scripts/_measure/pricing.py", "f672487a33fa4f9d54217407bcc1b6451b9cc27d"},
	{"skills/token-optimizer/scripts/_measure/quality_archive.py", "0da207f6c46fb5ee0c9c5f1eb835cfc76032bfa5"},
	{"skills/token-optimizer/scripts/_measure/quality_checkpoint.py", "4c0bf95d72f9cffc623b110ec5e6c36b6dca1b21"},
	{"skills/token-optimizer/scripts/_measure/quality_continuity.py", "52122fdfb76102741d03ab7557faf78af634d154"},
	{"skills/token-optimizer/scripts/_measure/runtime.py", "6b592a3d483d3263e453d6fb812ad93cb4f80ee3"},
	{"skills/token-optimizer/scripts/_measure/transcript_stream.py", "7082cac5d8fec116c116fda20125e28d0a805d02"},
	{"skills/token-optimizer/scripts/_measure/trends.py", "186095c238ec09f500d571460fdb399eabe5e0d0"},
	{"skills/token-optimizer/scripts/checkpoint_state.py", "16a48210be147db95a76a10b58126f1cb809e15a"},
	{"skills/token-optimizer/scripts/context_pressure.py", "b1f2ed263a485440c2d6997b2a54a460c0f6566f"},
}

// postToolPinsMatch: the plugin under root runs the Python the no-op port
// mirrors (posttooluse_runner._resolve_scripts_dir takes this scripts dir
// only when it holds measure.py).
func postToolPinsMatch(root string) bool { return pinsMatch(root, postToolPins) }

func pinsMatch(root string, pins []struct{ rel, blob string }) bool {
	if root == "" || !isFileFollow(filepath.Join(root, "skills", "token-optimizer", "scripts", "measure.py")) {
		return false
	}
	defer hookCacheSave()
	for _, pin := range pins {
		blob, ok := cachedBlobID(filepath.Join(root, filepath.FromSlash(pin.rel)))
		if !ok || blob != pin.blob {
			return false
		}
	}
	return true
}
