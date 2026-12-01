package main

// pt_quality_window.go: the context-window and compact-window resolution the
// quality scorer runs (slice B1 of the due quality tick, posttool-spec.md
// section 13), ported from skills/token-optimizer/scripts/_measure/audit.py:
// detect_context_window, _context_window_for_model_str, _claude_model_window,
// _configured_model_string, _plain_46_family, _promote_plain_46_window,
// _host_parse_int, _parse_compact_window_value, _clamp_compact_window,
// _canonical_compact_model_id, _model_settings_window, _compact_window_env,
// _resolve_compact_window, _interpolate_curve, _estimate_quality_with_curve,
// _degradation_band, score_to_grade; pricing._strip_provider_prefixes;
// lifecycle._resolve_feature_env / _settings_env_value / _load_settings_file /
// _read_settings_json; quality_archive._int_env / _scaled_tool_call_thresholds
// / _tool_call_warn_thresholds. Read-only: environment variables and JSON
// files, never a write. measure._cli_context_size is None in a hook run.
//
// Model strings and settings keys are handled for ASCII only (str.lower() and
// Python's Unicode \d are not reproduced for anything else): non-ASCII hands
// off, like every other ptQUnsure.

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

// ptQEnv is what the scorer reads besides quality_data: the process
// environment and the files measure.py resolves at import.
type ptQEnv struct {
	lookup    func(string) (string, bool) // os.environ.get
	claudeDir string                      // measure.CLAUDE_DIR (runtime_env.claude_home())
	cacheDir  string                      // measure.QUALITY_CACHE_DIR (local host: CLAUDE_DIR/token-optimizer)
	trendsDB  func() (string, bool)       // measure.TRENDS_DB (SNAPSHOT_DIR/trends.db); ok=false: unresolvable
	cwd       string                      // Path.cwd() ("" when it raises)
	now       time.Time                   // time.time()

	ctxWin    *ptQCtxWindow // detect_context_window's module cache
	ctxWinSrc string

	redactStatus    func() // the first redaction of the process writes redact-patterns-status.json (nil: nothing to do)
	skipRedactGuard bool   // tests: do not look at the real custom-redaction files
}

type ptQCtxWindow struct{ size int64 }

// ptQualityEnvLive is the environment of this process, for a local Claude
// host (Cowork resolves QUALITY_CACHE_DIR through plugin data: not ported).
func ptQualityEnvLive(now time.Time) (*ptQEnv, bool) {
	if !ptLocalHost() {
		return nil, false
	}
	home, ok := ptClaudeHome()
	if !ok {
		return nil, false
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	return &ptQEnv{
		lookup:    os.LookupEnv,
		claudeDir: home,
		cacheDir:  filepath.Join(home, "token-optimizer"),
		trendsDB: func() (string, bool) {
			snap, ok := ptSnapshotDir()
			if !ok {
				return "", false
			}
			return filepath.Join(snap, "trends.db"), true
		},
		cwd: cwd,
		now: now,
	}, true
}

// env is os.environ.get(key). Windows hands Go UTF-16 with lone surrogates
// as U+FFFD where Python keeps the surrogate: such a value is refused.
func (e *ptQEnv) env(key string) (string, bool) {
	v, ok := e.lookup(key)
	if ok && strings.ContainsRune(v, utf8.RuneError) {
		ptQFail("environment value with U+FFFD")
	}
	return v, ok
}

// ptQLower is str.lower() for ASCII (anything else is refused).
func ptQLower(s string) string {
	if !ptQASCII(s) {
		ptQFail("str.lower() of non-ASCII")
	}
	return strings.ToLower(s)
}

// ---- JSON files -------------------------------------------------------------------

const (
	ptQFileMissing    = iota // stat fails (Path.exists() False)
	ptQFileNotRegular        // exists, not a regular file
	ptQFileReadError         // open/read raised OSError
	ptQFileBadUTF8           // UnicodeDecodeError (a ValueError)
	ptQFileBadJSON           // json.JSONDecodeError (a ValueError)
	ptQFileOK
)

type ptQJSONFile struct {
	state int
	v     any // pyJSONLoads value when state == ptQFileOK
}

const ptQMaxJSONFile = 8 << 20

// ptQReadJSON is open(path, encoding="utf-8" or "utf-8-sig") + json.load.
// Text mode's newline translation cannot change what json.loads accepts
// (raw CR/LF are whitespace or invalid control characters either way).
func ptQReadJSON(path string, sig bool) ptQJSONFile {
	st, err := os.Stat(path)
	if err != nil {
		return ptQJSONFile{state: ptQFileMissing}
	}
	if !st.Mode().IsRegular() {
		return ptQJSONFile{state: ptQFileNotRegular}
	}
	if st.Size() > ptQMaxJSONFile {
		ptQFail("JSON file too large")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ptQJSONFile{state: ptQFileReadError}
	}
	if sig && len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		data = data[3:]
	}
	if !utf8.Valid(data) {
		return ptQJSONFile{state: ptQFileBadUTF8}
	}
	v, err := pyJSONLoads(string(data))
	if err != nil {
		if errors.Is(err, errPyJSONDecode) {
			return ptQJSONFile{state: ptQFileBadJSON}
		}
		ptQFail("JSON this port cannot judge")
	}
	return ptQJSONFile{state: ptQFileOK, v: v}
}

// pyObjSet is d[key] = v: an existing key keeps its position (and the dict
// is changed in place, as in Python); a new key goes last.
func pyObjSet(o pyObj, key string, v any) pyObj {
	for i := range o {
		if o[i].k == key {
			o[i].v = v
			return o
		}
	}
	out := make(pyObj, len(o), len(o)+4)
	copy(out, o)
	return append(out, pyKV{key, v})
}

// ---- settings env (lifecycle._settings_env_value) ---------------------------------

// loadSettingsFile is _load_settings_file: the dict, or nil.
func (e *ptQEnv) loadSettingsFile(path string) pyObj {
	f := ptQReadJSON(path, false)
	if f.state != ptQFileOK {
		return nil
	}
	o, _ := f.v.(pyObj)
	return o
}

func (e *ptQEnv) settingsEnvPaths() []string {
	var out []string
	if e.cwd != "" {
		out = append(out, filepath.Join(e.cwd, ".claude", "settings.local.json"),
			filepath.Join(e.cwd, ".claude", "settings.json"))
	}
	return append(out, filepath.Join(e.claudeDir, "settings.local.json"),
		filepath.Join(e.claudeDir, "settings.json"))
}

// ptQEnvStr is str(val) for a settings env value. A list or dict gives its
// repr, which starts with "[" or "{"; no reader of these variables can parse
// such a string (int() and the host parsers all reject it, and it is never
// truthy), so "[" stands in for it.
func ptQEnvStr(v any) string {
	switch v.(type) {
	case []any, pyObj, map[string]any:
		return "["
	}
	return ptQStr(v)
}

// settingsEnvValue is _settings_env_value(var) (ok=false: None).
func (e *ptQEnv) settingsEnvValue(name string) (string, bool) {
	for _, p := range e.settingsEnvPaths() {
		loaded := e.loadSettingsFile(p)
		if loaded == nil {
			continue
		}
		envBlock, _ := pyObjGet(loaded, "env")
		eb, isObj := envBlock.(pyObj)
		if !isObj {
			continue
		}
		if val, has := pyObjGet(eb, name); has {
			if val == nil {
				return "", false
			}
			return ptQEnvStr(val), true
		}
	}
	return "", false
}

// resolveFeatureEnv is _resolve_feature_env(var) (ok=false: None).
func (e *ptQEnv) resolveFeatureEnv(name string) (string, bool) {
	if v, ok := e.env(name); ok {
		return v, true
	}
	return e.settingsEnvValue(name)
}

// intEnv is _int_env(key, default). An invalid value prints a warning on
// stderr in Python: hand off.
func (e *ptQEnv) intEnv(key string, def int64) int64 {
	raw, _ := e.env(key)
	raw = pyStrip(raw)
	if raw == "" {
		return def
	}
	v, valid, sure := pyIntStr(raw)
	if !sure || !valid {
		ptQFail("_int_env warning or unusual int")
	}
	return v
}

// ---- model ids -----------------------------------------------------------------------

var (
	ptQModelIDRe             = mustPy(`^(?:claude[-_])?(fable|mythos|opus|sonnet|haiku)(?:[-_](\d+))?(?:[-_](\d+))?`, 0)
	ptQLegacyIDRe            = mustPy(`claude-(\d)(?:[-.](\d))?-(opus|sonnet|haiku)(?![a-z])`, 0)
	ptQOldClaudeRe           = mustPy(`claude[-_]?[0-3]\b`, 0)
	ptQDateSuffixRe          = mustPy(`[-@]\d{8}$`, 0)
	ptQKnownProviderPrefixes = map[string]bool{
		"anthropic": true, "openai": true, "google": true, "gemini": true, "vertex": true, "bedrock": true,
		"openrouter": true, "gateway": true, "litellm": true, "azure": true, "aws": true,
	}
	ptQDottedProviderTokens = map[string]bool{
		"anthropic": true, "openai": true, "google": true, "gemini": true, "vertex": true, "bedrock": true,
		"openrouter": true, "gateway": true, "litellm": true, "azure": true, "aws": true,
		"amazon": true, "us": true, "us-gov": true, "eu": true, "ap": true, "apac": true, "au": true, "ca": true,
		"cn": true, "global": true, "jp": true, "sa": true, "me": true, "af": true, "il": true,
	}
)

func ptQDropDateSuffix(m string) string {
	return pySub(ptQDateSuffixRe, m, func(*regexp2.Match) string { return "" }, 0)
}

// ptQGroup is m.group(n) ("" and false for None).
func ptQGroup(m *regexp2.Match, n int) (string, bool) {
	s, _, _, ok := pyreGroup(m, n)
	return s, ok
}

// ptQLastSlashPart is s.split("/")[-1].
func ptQLastSlashPart(s string) string {
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// ptStripProviderPrefixes is pricing._strip_provider_prefixes.
func ptStripProviderPrefixes(model string) string {
	value := ptQLower(pyStrip(model))
	for {
		// _DOTTED_PROVIDER_PREFIX_RE: a chain of "<token>." with known tokens.
		// A token holds no dot, so each step has exactly one candidate.
		if i := strings.IndexByte(value, '.'); i >= 0 && ptQDottedProviderTokens[value[:i]] {
			value = value[i+1:]
			continue
		}
		slash := strings.IndexByte(value, '/')
		colon := strings.IndexByte(value, ':')
		if slash == -1 && colon == -1 {
			return value
		}
		idx, delim := colon, byte(':')
		if slash != -1 && (colon == -1 || slash < colon) {
			idx, delim = slash, '/'
		}
		prefix, rest := value[:idx], value[idx+1:]
		if rest == "" || strings.IndexFunc(rest, func(r rune) bool { return r >= 'a' && r <= 'z' }) < 0 {
			return value
		}
		if delim == '/' || ptQKnownProviderPrefixes[prefix] {
			value = rest
			continue
		}
		return value
	}
}

// ptQSmallInt is int(digits) for an ASCII digit group of the model regex.
func ptQSmallInt(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		ptQFail("model version number outside int64")
	}
	return n
}

// claudeModelWindow is _claude_model_window(model_str) for a str.
func ptClaudeModelWindow(modelStr string) int64 {
	m := ptStripProviderPrefixes(ptQLastSlashPart(modelStr))
	if m == "" {
		return 200_000
	}
	oneM := strings.Contains(m, "[1m]") || strings.Contains(m, "1000k")
	m = pyStrip(strings.ReplaceAll(m, "[1m]", ""))
	m = pyStrip(ptQDropDateSuffix(m))
	match := pyMatch(ptQModelIDRe, m)
	if match == nil {
		if pySearch(ptQLegacyIDRe, m) != nil || pySearch(ptQOldClaudeRe, m) != nil || strings.Contains(m, "instant") {
			return 200_000
		}
		return 1_000_000
	}
	family, _ := ptQGroup(match, 1)
	if family == "fable" || family == "mythos" {
		return 1_000_000
	}
	majorRaw, hasMajor := ptQGroup(match, 2)
	minorRaw, hasMinor := ptQGroup(match, 3)
	var major, minor int64
	if hasMajor && majorRaw != "" {
		major = ptQSmallInt(majorRaw)
	} else {
		hasMajor = false
	}
	if hasMinor && minorRaw != "" {
		minor = ptQSmallInt(minorRaw)
	}
	switch family {
	case "haiku":
		if !hasMajor {
			return 200_000
		}
		if major > 5 || (major == 5 && minor >= 5) {
			return 1_000_000
		}
		return 200_000
	case "sonnet":
		if !hasMajor || major >= 5 {
			return 1_000_000
		}
		if major == 4 && minor == 6 {
			if oneM {
				return 1_000_000
			}
			return 200_000
		}
		return 200_000
	case "opus":
		if !hasMajor || major >= 5 {
			return 1_000_000
		}
		if major == 4 && minor >= 7 {
			return 1_000_000
		}
		if major == 4 && minor == 6 {
			if oneM {
				return 1_000_000
			}
			return 200_000
		}
		return 200_000
	}
	return 1_000_000
}

// contextWindowForModelStr is _context_window_for_model_str (nil: None). An
// explicit TOKEN_OPTIMIZER_CONTEXT_SIZE int is returned as is (0 and
// negatives included).
func (e *ptQEnv) contextWindowForModelStr(model *string) *int64 {
	if v, _ := e.env("CLAUDE_CODE_DISABLE_1M_CONTEXT"); v == "1" {
		w := int64(200_000)
		return &w
	}
	raw, _ := e.env("TOKEN_OPTIMIZER_CONTEXT_SIZE")
	if raw = pyStrip(raw); raw != "" {
		v, valid, sure := pyIntStr(raw)
		if !sure {
			ptQFail("TOKEN_OPTIMIZER_CONTEXT_SIZE int() not judged")
		}
		if valid {
			if v > pyExactInt || v < -pyExactInt {
				ptQFail("context size beyond 2**53")
			}
			return &v
		}
	}
	m := ""
	if model != nil {
		m = pyStrip(ptQLower(*model))
	}
	if m == "" {
		return nil
	}
	w := ptClaudeModelWindow(m)
	return &w
}

// modelContextWindow is _context_window_for_model_str(model) for callers
// outside the scorer (the transcript parser's "model_context_window"):
// ok=false when this port cannot be sure.
func (e *ptQEnv) modelContextWindow(model *string) (w *int64, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(ptQUnsure); !is {
				panic(r)
			}
			w, ok = nil, false
		}
	}()
	return e.contextWindowForModelStr(model), true
}

// detectContextWindow is detect_context_window() (module-cached).
func (e *ptQEnv) detectContextWindow() (int64, string) {
	if e.ctxWin != nil {
		return e.ctxWin.size, e.ctxWinSrc
	}
	size, src := e.detectContextWindowUncached()
	e.ctxWin, e.ctxWinSrc = &ptQCtxWindow{size}, src
	return size, src
}

func ptQWindowLabel(w int64) string {
	if w >= 1_000_000 {
		return "1M"
	}
	return "200K"
}

func (e *ptQEnv) detectContextWindowUncached() (int64, string) {
	disable, _ := e.resolveFeatureEnv("CLAUDE_CODE_DISABLE_1M_CONTEXT")
	ctxRaw, _ := e.resolveFeatureEnv("TOKEN_OPTIMIZER_CONTEXT_SIZE")
	ctxRaw = pyStrip(ctxRaw)
	d := pyStrip(disable)
	if ptQASCII(d) {
		switch strings.ToLower(d) {
		case "1", "true", "yes", "on":
			return 200_000, "env: CLAUDE_CODE_DISABLE_1M_CONTEXT"
		}
	}
	if ctxRaw != "" {
		v, valid, sure := pyIntStr(ctxRaw)
		if !sure && !valid {
			ptQFail("TOKEN_OPTIMIZER_CONTEXT_SIZE int() not judged")
		}
		if valid && !sure {
			ptQFail("TOKEN_OPTIMIZER_CONTEXT_SIZE outside int64")
		}
		if valid && v > 0 {
			if v > pyExactInt {
				ptQFail("context size beyond 2**53")
			}
			return v, "env: TOKEN_OPTIMIZER_CONTEXT_SIZE"
		}
	}
	model, _ := e.env("CLAUDE_MODEL")
	model = ptQLower(model)
	if model == "" {
		model, _ = e.env("ANTHROPIC_MODEL")
		model = ptQLower(model)
	}
	if model != "" {
		if strings.Contains(model, "3-haiku") {
			ptQFail("detect_context_window prints a retirement warning")
		}
		w := ptClaudeModelWindow(model)
		return w, "model: " + model + " (" + ptQWindowLabel(w) + ")"
	}
	for _, name := range []string{"config.json", "settings.json"} {
		f := ptQReadJSON(filepath.Join(e.claudeDir, name), false)
		switch f.state {
		case ptQFileMissing, ptQFileNotRegular, ptQFileReadError, ptQFileBadJSON:
			continue
		case ptQFileBadUTF8:
			ptQFail("UnicodeDecodeError escapes detect_context_window")
		}
		cfg, isObj := f.v.(pyObj)
		if !isObj {
			ptQFail("cfg.get on a non-dict escapes detect_context_window")
		}
		var m any = ""
		if v, _ := pyObjGet(cfg, "model"); ptQTruthy(v) {
			m = v
		} else if v, _ := pyObjGet(cfg, "primaryModel"); ptQTruthy(v) {
			m = v
		}
		ms, isStr := m.(string)
		if !isStr {
			ptQFail(".lower() on a non-str model escapes detect_context_window")
		}
		ms = ptQLower(ms)
		if ms == "" {
			continue
		}
		if strings.Contains(ms, "3-haiku") {
			ptQFail("detect_context_window prints a retirement warning")
		}
		w := ptClaudeModelWindow(ms)
		return w, strings.TrimSuffix(name, ".json") + ": " + ms + " (" + ptQWindowLabel(w) + ")"
	}
	return 1_000_000, "default (1M, Sonnet 5+/Opus 4.7+/Haiku 5.5 native. Override: TOKEN_OPTIMIZER_CONTEXT_SIZE)"
}

// configuredModelString is _configured_model_string().
func (e *ptQEnv) configuredModelString() string {
	for _, name := range []string{"CLAUDE_MODEL", "ANTHROPIC_MODEL"} {
		v, _ := e.env(name)
		if v = ptQLower(pyStrip(v)); v != "" {
			return v
		}
	}
	for _, name := range []string{"config.json", "settings.json"} {
		f := ptQReadJSON(filepath.Join(e.claudeDir, name), false)
		if f.state != ptQFileOK {
			continue // not a file, OSError, UnicodeDecodeError, JSONDecodeError
		}
		cfg, isObj := f.v.(pyObj)
		if !isObj {
			continue // AttributeError
		}
		var m any = ""
		if v, _ := pyObjGet(cfg, "model"); ptQTruthy(v) {
			m = v
		} else if v, _ := pyObjGet(cfg, "primaryModel"); ptQTruthy(v) {
			m = v
		}
		if s, isStr := m.(string); isStr && pyStrip(s) != "" {
			return ptQLower(pyStrip(s))
		}
	}
	return ""
}

// plain46Family is _plain_46_family ("" for None).
func ptPlain46Family(model *string) string {
	s := ""
	if model != nil {
		s = *model
	}
	m := ptStripProviderPrefixes(ptQLastSlashPart(s))
	if m == "" || strings.Contains(m, "[1m]") || strings.Contains(m, "1000k") {
		return ""
	}
	m = pyStrip(ptQDropDateSuffix(m))
	match := pyMatch(ptQModelIDRe, m)
	if match == nil {
		return ""
	}
	family, _ := ptQGroup(match, 1)
	major, okMajor := ptQGroup(match, 2)
	minor, okMinor := ptQGroup(match, 3)
	if (family == "opus" || family == "sonnet") && okMajor && major == "4" && okMinor && minor == "6" {
		return family
	}
	return ""
}

// promotePlain46Window is _promote_plain_46_window: (window, source or "",
// inferred_from_tokens).
func (e *ptQEnv) promotePlain46Window(model *string, window int64, contextTokens *pyNum) (int64, string, bool) {
	family := ptPlain46Family(model)
	if family == "" || window >= 1_000_000 {
		return window, "", false
	}
	withSuffix := pyStrip(*model) + "[1m]"
	pp := e.contextWindowForModelStr(&withSuffix)
	if pp == nil {
		ptQFail("unreachable: no window for a non-empty model")
	}
	promoted := *pp
	if promoted <= window {
		return window, "", false
	}
	configured := e.configuredModelString()
	if strings.Contains(configured, "[1m]") {
		c := pyMatch(ptQModelIDRe, ptQDropDateSuffix(pyStrip(strings.ReplaceAll(configured, "[1m]", ""))))
		if c != nil {
			g1, _ := ptQGroup(c, 1)
			g2, ok2 := ptQGroup(c, 2)
			g3, ok3 := ptQGroup(c, 3)
			if g1 == family && (!ok2 || (g2 == "4" && ok3 && g3 == "6")) {
				return promoted, "settings/env model [1m]: " + configured, false
			}
		}
	}
	if contextTokens != nil && contextTokens.float() > float64(window) {
		return promoted, "observed tokens above the 200K window (plain 4.6 id, 1M variant)", true
	}
	return window, "", false
}

// ---- compact window ----------------------------------------------------------------------

const (
	ptQCompactWindowMin       = 100_000
	ptQCompactWindowMax       = 1_000_000
	ptQCompactWindow1MDefault = 967_000
)

var (
	ptQHostSciRe         = mustPy(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)[eE][+-]?[0-9]+$`, 0)
	ptQHostGroupedRe     = mustPy("^[+-]?[0-9]{1,3}([_,   ])[0-9]{3}(?:\\1[0-9]{3})*$", 0)
	ptQHostSeparatorRe   = mustPy("[_,   ]", 0)
	ptQHostIntPrefixRe   = mustPy(`^[+-]?[0-9]+`, 0)
	ptQHostFloatPrefixRe = mustPy(`^[+-]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]+)?`, 0)
)

// ptQBigOfFloat is int(f) for a finite float, exactly.
func ptQBigOfFloat(f float64) *big.Int {
	z, _ := new(big.Float).SetFloat64(math.Trunc(f)).Int(nil)
	return z
}

// ptHostParseInt is _host_parse_int(raw) for a str (nil: None).
func ptHostParseInt(raw string) *big.Int {
	text := pyStrip(raw)
	if pyStrLen(text) <= 32 {
		if pyMatch(ptQHostSciRe, text) != nil {
			f, err := strconv.ParseFloat(text, 64)
			if err != nil {
				if ne, ok := err.(*strconv.NumError); !ok || ne.Err != strconv.ErrRange {
					ptQFail("float() of a matched host number")
				}
			}
			if math.IsInf(f, 0) || math.IsNaN(f) || f != math.Trunc(f) {
				return nil
			}
			return ptQBigOfFloat(f)
		}
		if pyMatch(ptQHostGroupedRe, text) != nil {
			digits := pySub(ptQHostSeparatorRe, text, func(*regexp2.Match) string { return "" }, 0)
			z, ok := new(big.Int).SetString(digits, 10)
			if !ok {
				ptQFail("grouped host number")
			}
			return z
		}
	}
	m := pyMatch(ptQHostIntPrefixRe, text)
	if m == nil {
		return nil
	}
	digits := m.String()
	if len(strings.TrimLeft(digits, "+-")) > 4300 {
		ptQFail("int() above the str-digits limit raises")
	}
	z, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		ptQFail("host int prefix")
	}
	return z
}

// ptParseCompactWindowValue is _parse_compact_window_value(value) (nil: None).
func ptParseCompactWindowValue(value any, present bool) *big.Int {
	if !present {
		return nil
	}
	switch x := value.(type) {
	case nil, bool:
		return nil
	case string:
		p := ptHostParseInt(x)
		if p != nil && p.Sign() > 0 {
			return p
		}
		return nil
	case []any, pyObj, map[string]any:
		return nil // str(container) starts with "[" or "{": no host parser matches
	case json.Number:
		if pyNumberIsInt(x) {
			z, ok := new(big.Int).SetString(string(x), 10)
			if !ok {
				ptQFail("JSON int")
			}
			if z.Sign() <= 0 {
				return nil
			}
			return z
		}
		return ptParseCompactWindowValue(pyFloatOf(x), true)
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) || x <= 0 {
			return nil
		}
		return ptQBigOfFloat(x)
	}
	ptQFail("compact window value of an unexpected type")
	return nil
}

// ptClampCompactWindow is _clamp_compact_window.
func ptClampCompactWindow(t *big.Int) int64 {
	if t.Cmp(big.NewInt(ptQCompactWindowMax)) > 0 {
		return ptQCompactWindowMax
	}
	if t.Cmp(big.NewInt(ptQCompactWindowMin)) < 0 {
		return ptQCompactWindowMin
	}
	return t.Int64()
}

// ptCanonicalCompactModelID is _canonical_compact_model_id for a str.
func ptCanonicalCompactModelID(model string) string {
	m := ptQLower(pyStrip(model))
	if m == "" {
		return ""
	}
	m = ptStripProviderPrefixes(ptQLastSlashPart(m))
	m = pyStrip(strings.ReplaceAll(m, "[1m]", ""))
	m = ptQDropDateSuffix(m)
	if m != "" && !strings.HasPrefix(m, "claude-") {
		m = "claude-" + m
	}
	return m
}

// ptModelSettingsWindow is _model_settings_window: (value, key, found).
func ptModelSettingsWindow(model *string, modelSettings any) (any, string, bool) {
	ms, isObj := modelSettings.(pyObj)
	if !isObj || model == nil || *model == "" {
		return nil, "", false
	}
	raw := ptQLower(pyStrip(*model))
	canon := ptCanonicalCompactModelID(*model)
	family := ""
	if fm := pyMatch(ptQModelIDRe, canon); fm != nil {
		family, _ = ptQGroup(fm, 1)
	}
	for _, matchFamily := range []bool{false, true} {
		for _, kv := range ms {
			entry, isEntry := kv.v.(pyObj)
			if !isEntry {
				continue
			}
			val, has := pyObjGet(entry, "autoCompactWindow")
			if !has {
				continue
			}
			keyL := ptQLower(pyStrip(kv.k))
			var hit bool
			if matchFamily {
				hit = family != "" && keyL == family
			} else {
				hit = keyL == raw || ptCanonicalCompactModelID(keyL) == canon
			}
			if hit {
				return val, kv.k, true
			}
		}
	}
	return nil, "", false
}

// ptQRepr is repr(v) for the scalars a settings value can be.
func ptQRepr(v any) string {
	switch x := v.(type) {
	case string:
		return pyReprStr(x)
	case []any, pyObj, map[string]any:
		ptQFail("repr of a container")
	}
	return ptQStr(v)
}

type ptQCompactWindow struct {
	tokens       int64
	source       string
	userOverride bool
	modelWindow  int64
}

// compactWindowEnv is _compact_window_env(): (value, present) per variable.
func (e *ptQEnv) compactWindowEnv() (win string, hasWin bool, pct string, hasPct bool) {
	win, hasWin = e.resolveFeatureEnv("CLAUDE_CODE_AUTO_COMPACT_WINDOW")
	pct, hasPct = e.resolveFeatureEnv("CLAUDE_AUTOCOMPACT_PCT_OVERRIDE")
	return
}

// readSettingsJSON is _read_settings_json()[0], made a dict.
func (e *ptQEnv) readSettingsJSON() pyObj {
	f := ptQReadJSON(filepath.Join(e.claudeDir, "settings.json"), true)
	if f.state != ptQFileOK {
		return pyObj{}
	}
	if o, ok := f.v.(pyObj); ok {
		return o
	}
	return pyObj{}
}

// resolveCompactWindow is _resolve_compact_window(model) with the live env
// and settings.json.
func (e *ptQEnv) resolveCompactWindow(model *string) ptQCompactWindow {
	rawEnv, hasEnv, rawPct, hasPct := e.compactWindowEnv()
	settings := e.readSettingsJSON()

	var modelWindow int64
	if mw := e.contextWindowForModelStr(model); mw != nil && *mw != 0 {
		modelWindow = *mw
	} else {
		modelWindow, _ = e.detectContextWindow()
	}
	defaultTokens := modelWindow
	defaultSource := "default (model window " + strconv.FormatInt(modelWindow, 10) + ")"
	if modelWindow >= 1_000_000 {
		defaultTokens = ptQCompactWindow1MDefault
		defaultSource = "default (~967K for 1M-native models)"
	}

	var tokens int64
	source := ""
	override := false
	if parsed := ptParseCompactWindowValue(rawEnv, hasEnv); parsed != nil {
		tokens = ptClampCompactWindow(parsed)
		source = "env CLAUDE_CODE_AUTO_COMPACT_WINDOW=" + rawEnv
		ts := strconv.FormatInt(tokens, 10)
		if pyStrip(rawEnv) != ts {
			if parsed.Cmp(big.NewInt(tokens)) == 0 {
				source += " (read as " + parsed.String() + ")"
			} else {
				bound := "capped at"
				if parsed.Cmp(big.NewInt(tokens)) < 0 {
					bound = "floored to"
				}
				source += " (read as " + parsed.String() + ", " + bound + " " + ts + ")"
			}
		}
		override = true
	} else {
		prefix := ""
		msAll, _ := pyObjGet(settings, "modelSettings")
		msVal, msKey, found := ptModelSettingsWindow(model, msAll)
		if parsedMs := ptParseCompactWindowValue(msVal, found); parsedMs != nil {
			tokens = ptClampCompactWindow(parsedMs)
			source = "modelSettings[" + msKey + "].autoCompactWindow=" + ptQStr(msVal)
			override = true
		} else if s, isStr := msVal.(string); found && isStr && s == "auto" {
			tokens = defaultTokens
			source = "modelSettings[" + msKey + "].autoCompactWindow='auto' " +
				"(tuned default, top-level autoCompactWindow not used); " + defaultSource
		} else {
			if found && msVal != nil {
				prefix = "modelSettings[" + msKey + "].autoCompactWindow=" + ptQRepr(msVal) + " (not a window, ignored); "
			}
			topVal, hasTop := pyObjGet(settings, "autoCompactWindow")
			if parsedTop := ptParseCompactWindowValue(topVal, hasTop); parsedTop != nil {
				tokens = ptClampCompactWindow(parsedTop)
				source = prefix + "autoCompactWindow=" + ptQStr(topVal)
				override = true
			} else {
				tokens = defaultTokens
				source = prefix + defaultSource
			}
		}
	}

	if tokens > modelWindow {
		tokens = modelWindow
		source += "; capped at model window " + strconv.FormatInt(modelWindow, 10)
	}

	if hasPct {
		if m := pyMatch(ptQHostFloatPrefixRe, pyStrip(rawPct)); m != nil {
			pct, err := strconv.ParseFloat(m.String(), 64)
			if err != nil {
				if ne, ok := err.(*strconv.NumError); !ok || ne.Err != strconv.ErrRange {
					ptQFail("float() of a matched percentage")
				}
			}
			if !math.IsInf(pct, 0) && !math.IsNaN(pct) && pct >= 1 && pct < 100 {
				tokens = pyTruncInt(float64(float64(pyI(tokens).float()*pct) / 100))
				source += " x CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=" + pyFormatG(pct) + "%"
				override = true
			}
		}
	}
	return ptQCompactWindow{tokens: tokens, source: source, userOverride: override, modelWindow: modelWindow}
}

// ---- curve, band, grade, thresholds ---------------------------------------------------

type ptQCurvePoint struct {
	x float64
	y int64
}

// _MRCR_CURVE.
var ptQMRCRCurve = []ptQCurvePoint{
	{0.0, 98}, {0.10, 96}, {0.25, 93}, {0.50, 88}, {0.60, 84},
	{0.70, 80}, {0.80, 78}, {0.90, 77}, {1.00, 76},
}

// ptInterpolateCurve is _interpolate_curve(value, curve).
func ptInterpolateCurve(value pyNum, curve []ptQCurvePoint) int64 {
	value = pyMaxN(pyFl(curve[0].x), pyMinN(pyFl(curve[len(curve)-1].x), value))
	for i := 0; i+1 < len(curve); i++ {
		x0, y0, x1, y1 := curve[i].x, curve[i].y, curve[i+1].x, curve[i+1].y
		if pyLE(pyFl(x0), value) && pyLE(value, pyFl(x1)) {
			t := pyI(0)
			if x1 > x0 {
				t = pyDivN(pySubN(value, pyFl(x0)), pyFl(float64(x1-x0)))
			}
			return pyRound0(pyAddN(pyI(y0), pyMulN(t, pyI(y1-y0))))
		}
	}
	return curve[len(curve)-1].y
}

// ptEstimateQualityWithCurve is _estimate_quality_with_curve(fill_pct, ...)
// (the one curve is a fill fraction, so model and window are not read).
func ptEstimateQualityWithCurve(fill pyNum) (int64, string) {
	fill = pyMaxN(pyFl(0.0), pyMinN(pyFl(1.0), fill))
	return ptInterpolateCurve(fill, ptQMRCRCurve), "anthropic-default"
}

// ptDegradationBand is _degradation_band(fill_pct)[0].
func ptDegradationBand(fill pyNum) string {
	switch {
	case pyLT(fill, pyFl(0.50)):
		return "PEAK ZONE"
	case pyLT(fill, pyFl(0.70)):
		return "DEGRADATION STARTING"
	case pyLT(fill, pyFl(0.80)):
		return "QUALITY DROPPING"
	}
	return "SEVERE"
}

// ptScoreToGrade is score_to_grade for an int score.
func ptScoreToGrade(score int64) string {
	switch {
	case score >= 90:
		return "S"
	case score >= 80:
		return "A"
	case score >= 70:
		return "B"
	case score >= 55:
		return "C"
	case score >= 40:
		return "D"
	}
	return "F"
}

type ptQThreshold struct {
	at      int64
	level   string
	message string
}

// toolCallWarnThresholds is _tool_call_warn_thresholds() (via
// _scaled_tool_call_thresholds; detect_context_window has already
// succeeded once in compute_quality_score, so its except never fires).
func (e *ptQEnv) toolCallWarnThresholds() []ptQThreshold {
	ctx, _ := e.detectContextWindow()
	if ctx > 1_000_000_000_000 {
		ptQFail("context window too large for the threshold scaling")
	}
	base := pyDivN(pyI(ctx), pyI(200_000)).f
	scale := pyMaxN(pyFl(1.0), pyFl(ptPyPow(base, 1.3)))
	warn := e.intEnv("TOKEN_OPTIMIZER_TOOL_CALL_WARN", pyTruncInt(pyMulN(pyI(25), scale).f))
	crit := e.intEnv("TOKEN_OPTIMIZER_TOOL_CALL_CRITICAL", pyTruncInt(pyMulN(pyI(40), scale).f))
	return []ptQThreshold{
		{crit, "CRITICAL", strconv.FormatInt(crit, 10) + "+ tool calls, adherence degraded"},
		{warn, "WARNING", strconv.FormatInt(warn, 10) + "+ tool calls, consider fresh session"},
	}
}
