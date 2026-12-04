package main

// ss_settings_hooks.go: the hook and statusLine passes over settings.json that
// ensure-health runs (lifecycle.py unless noted):
//
//	_hook_command_identity (1900), _find_plugin_hooks_json (1849),
//	_resolve_hook_command (1858), _cleanup_duplicate_plugin_hooks_from_settings (2025)
//	_reconcile_sessionend_fossils (1532) probe        -> hand-off when there is work
//	_fix_stale_settings_paths (2872)                   -> hand-off when a root is rewritten
//	_stable_marketplace_script_path (2810), _get_statusline_path (2846)
//	_migrate_statusline_to_stable_path (2959), _statusline_js_in_command (3024),
//	_statusline_cmd_is_ours (3036), _heal_dangling_statusline (3068)
//	_fix_malformed_hook_commands (3212) = hook_heal.heal_settings with
//	hook_provenance.Provenance (ledger, verdicts, finish)  -> hand-off on any write

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/dlclark/regexp2"
)

// ---- hook identity --------------------------------------------------------------

var (
	ssResolverRe   = mustPy(`D="\$\(ls -d [^()]*\)"`, 0)
	ssPyNameRe     = mustPy(`([\w.-]+\.py)`, 0)
	ssCosmeticFlag = map[string]bool{"--quiet": true, "-q": true, "--warn": true, "--verbose": true, "-v": true}
	ssShellNoise   = map[string]bool{"2>/dev/null": true, "||": true, "true": true, "&&": true, "|": true,
		"sort": true, "tail": true, "-V": true, "-1": true, "-n": true, "head": true}
	ssNonPyLead = map[string]bool{"test": true, "-f": true, "&&": true, "||": true, "true": true,
		"python3": true, "python": true, "bash": true, "-c": true}
)

func ssRuneHead(s string, n int) string { return runeSlice(s, 0, n) }

// ssWinPathName is PureWindowsPath(s).name for a token ending in ".py".
func ssWinPathName(s string) string {
	if strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, "//") || strings.HasPrefix(s, `\/`) || strings.HasPrefix(s, `/\`) {
		ptQFail("unc_hook_path")
	}
	if len(s) >= 2 && s[1] == ':' && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) {
		s = s[2:]
	}
	return s[strings.LastIndexAny(s, `/\`)+1:]
}

func ssIdentityJoin(script, subcmd, mode string) string {
	switch {
	case subcmd != "" && mode != "":
		return script + ":" + subcmd + ":" + mode
	case subcmd != "":
		return script + ":" + subcmd
	case mode != "":
		return script + ":" + mode
	}
	return script
}

// ssHookCommandIdentity is _hook_command_identity(cmd) for a str.
func ssHookCommandIdentity(cmd string) string {
	if cmd == "" {
		return ""
	}
	if pyUnicodeRisky(cmd) {
		ptQFail("hook_identity_unicode")
	}
	if strings.Contains(cmd, `D="$(ls -d `) {
		cmd = pySub(ssResolverRe, cmd, func(*regexp2.Match) string { return `D=""` }, 0)
	}
	if strings.Contains(cmd, "$(") || strings.Contains(cmd, "`") {
		if m := pySearch(ssPyNameRe, cmd); m != nil {
			script, _, _, _ := pyreGroup(m, 1)
			rs := []rune(cmd)
			cut := -1
			for i, r := range rs {
				if r == ')' || r == '`' {
					cut = i
				}
			}
			after := ""
			if cut >= 0 && cut+1 < len(rs) {
				after = string(rs[cut+1:])
			}
			var clean []string
			for _, t := range pyFields(after) {
				if !ssCosmeticFlag[t] && !ssShellNoise[t] && !strings.HasPrefix(t, "2>") {
					clean = append(clean, t)
				}
			}
			subcmd, mode := "", ""
			for _, t := range clean {
				if !strings.HasPrefix(t, "-") {
					subcmd = t
					break
				}
			}
			for _, t := range clean {
				if strings.HasPrefix(t, "-") && !ssCosmeticFlag[t] {
					mode = t
					break
				}
			}
			return ssIdentityJoin(script, subcmd, mode)
		}
	}
	tokens, err := ptShlexSplit(cmd)
	if err != nil {
		return ssRuneHead(cmd, 80)
	}
	for len(tokens) > 0 {
		t := tokens[len(tokens)-1]
		if t != "||" && t != "true" && t != "&&" {
			break
		}
		tokens = tokens[:len(tokens)-1]
	}
	pyIdx := -1
	for i, t := range tokens {
		if strings.HasSuffix(t, ".py") {
			pyIdx = i
		}
	}
	if pyIdx < 0 {
		for i, t := range tokens {
			if ssNonPyLead[t] {
				continue
			}
			next := ""
			if i+1 < len(tokens) {
				next = tokens[i+1]
			}
			if t == "echo" && next != "" {
				first := ""
				if f := pyFields(next); len(f) > 0 {
					first = f[0]
				}
				return "echo:" + ssRuneHead(first, 20)
			}
			return t + ":" + ssRuneHead(next, 20)
		}
		return ssRuneHead(cmd, 80)
	}
	script := ssWinPathName(tokens[pyIdx])
	tail := tokens[pyIdx+1:]
	if len(tail) == 0 {
		return script
	}
	subcmd, mode := "", ""
	for _, t := range tail {
		if !strings.HasPrefix(t, "-") {
			subcmd = t
			break
		}
	}
	for _, t := range tail {
		if strings.HasPrefix(t, "-") && !ssCosmeticFlag[t] {
			mode = t
			break
		}
	}
	return ssIdentityJoin(script, subcmd, mode)
}

// ssIdentityOf is _hook_command_identity(h.get("command", "")) for any value.
func ssIdentityOf(v any) string {
	if !ptQTruthy(v) {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		ptQFail("hook_identity_non_str_command")
	}
	return ssHookCommandIdentity(s)
}

// ---- plugin hooks.json -------------------------------------------------------------

// ssFindPluginHooksJSON is _find_plugin_hooks_json ("" = None): RUNTIME_DIR
// (= CLAUDE_DIR on a local host) /token-optimizer/hooks/hooks.json, then
// <resolved measure.py>.parents[3]/hooks/hooks.json.
func ssFindPluginHooksJSON(c *ssCtx) string {
	for _, p := range []string{
		filepath.Join(c.env.claudeDir, "token-optimizer", "hooks", "hooks.json"),
		filepath.Join(ssInstallRoot(c), "hooks", "hooks.json"),
	} {
		if ptQExists(p) {
			return p
		}
	}
	return ""
}

// ssInstallRoot is Path(measure.__file__).resolve().parents[3].
func ssInstallRoot(c *ssCtx) string {
	p := ssMeasurePy(c)
	for i := 0; i < 4; i++ {
		p = filepath.Dir(p)
	}
	return p
}

// ssResolveHookCommand is _resolve_hook_command(t, root) on Windows.
func ssResolveHookCommand(t, root string) string {
	if t == "" {
		return t
	}
	root = strings.ReplaceAll(root, `\`, "/")
	t = strings.ReplaceAll(t, "${CLAUDE_PLUGIN_ROOT}", root)
	return strings.ReplaceAll(t, "$CLAUDE_PLUGIN_ROOT", root)
}

// ssPyExc is an exception that escapes to an ensure-health block's handler.
type ssPyExc struct{ msg string }

func (e ssPyExc) Error() string { return e.msg }

func ssNoAttr(v any, attr string) error {
	return ssPyExc{"'" + ssPyTypeName(v) + "' object has no attribute '" + attr + "'"}
}

// ssIterHooks is `for h in group.get("hooks", [])`: dict entries only (a str
// or dict yields no dict); a value that is not iterable raises.
func ssIterHooks(v any) ([]any, error) {
	switch x := v.(type) {
	case []any:
		return x, nil
	case string, pyObj:
		return nil, nil
	}
	return nil, ssPyExc{"'" + ssPyTypeName(v) + "' object is not iterable"}
}

func ssDupKey(event, matcher, ident string) string {
	return event + "\x00" + matcher + "\x00" + ident
}

// ssCleanupDuplicatePluginHooks is
// _cleanup_duplicate_plugin_hooks_from_settings(dry_run=False): the number
// removed, or the exception that escapes it.
func ssCleanupDuplicatePluginHooks(c *ssCtx) (int, error) {
	installed, err := ssPluginInstalled(c)
	if err != nil {
		return 0, err
	}
	if !installed {
		return 0, nil
	}
	hj := ssFindPluginHooksJSON(c)
	if hj == "" {
		return 0, nil
	}
	text, err := ssReadText(hj)
	if err == errSsTextDecode {
		return 0, ssPyExc{"'utf-8' codec can't decode hooks.json"}
	}
	if err != nil {
		return 0, nil
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return 0, nil
	}
	ph, isObj := v.(pyObj)
	if !isObj {
		return 0, ssNoAttr(v, "get")
	}
	desired := ptQGet(ph, "hooks", pyObj{})
	if !ptQTruthy(desired) {
		return 0, nil
	}
	dd, isObj := desired.(pyObj)
	if !isObj {
		return 0, ssNoAttr(desired, "items")
	}
	ids := map[string]bool{}
	for _, ev := range dd {
		groups, isList := ev.v.([]any)
		if !isList {
			continue
		}
		for _, g := range groups {
			grp, isObj := g.(pyObj)
			if !isObj {
				continue
			}
			matcher, isStr := ptQGet(grp, "matcher", "").(string)
			if !isStr {
				ptQFail("plugin_hook_matcher_non_str")
			}
			hs, err := ssIterHooks(ptQGet(grp, "hooks", []any{}))
			if err != nil {
				return 0, err
			}
			for _, h := range hs {
				ho, isObj := h.(pyObj)
				if !isObj {
					continue
				}
				if id := ssIdentityOf(ptQGet(ho, "command", "")); id != "" {
					ids[ssDupKey(ev.k, matcher, id)] = true
				}
			}
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	current, ok := ssSettingsReadForWrite(c)
	if !ok {
		current = pyObj{}
	}
	ch := ptQGet(current, "hooks", nil)
	if !ptQTruthy(ch) {
		return 0, nil
	}
	chd, isObj := ch.(pyObj)
	if !isObj {
		return 0, ssNoAttr(ch, "items")
	}
	removed := 0
	newHooks := pyObj{}
	for _, ev := range chd {
		groups, isList := ev.v.([]any)
		if !isList {
			newHooks = append(newHooks, ev)
			continue
		}
		var newGroups []any
		for _, g := range groups {
			grp, isObj := g.(pyObj)
			if !isObj {
				newGroups = append(newGroups, g)
				continue
			}
			mv := ptQGet(grp, "matcher", "")
			matcher, isStr := mv.(string)
			switch mv.(type) {
			case []any, pyObj:
				return 0, ssPyExc{"unhashable type: '" + ssPyTypeName(mv) + "'"}
			}
			list, isList := ptQGet(grp, "hooks", []any{}).([]any)
			if !isList {
				newGroups = append(newGroups, g)
				continue
			}
			kept := make([]any, 0, len(list))
			for _, h := range list {
				ho, isObj := h.(pyObj)
				if !isObj {
					kept = append(kept, h)
					continue
				}
				id := ssIdentityOf(ptQGet(ho, "command", ""))
				if id != "" && isStr && ids[ssDupKey(ev.k, matcher, id)] {
					removed++
					continue
				}
				kept = append(kept, h)
			}
			if len(kept) > 0 {
				newGroups = append(newGroups, pyObjSet(ssObjCopy(grp), "hooks", kept))
			}
		}
		if len(newGroups) > 0 {
			newHooks = append(newHooks, pyKV{ev.k, newGroups})
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if !ssWriteSettingsAtomic(c, pyObjSet(ssObjCopy(current), "hooks", newHooks)) {
		return 0, nil
	}
	return removed, nil
}

// ---- SessionEnd fossil probe -----------------------------------------------------------

var ssSessionEndCmdRe = mustPy(`\bmeasure\.py['"]?\s+(?:collect|session-end-flush)(?![\w-])`, 0)

func ssAnyStringMatches(v any, re func(string) bool) bool {
	switch x := v.(type) {
	case string:
		return re(x)
	case []any:
		for _, e := range x {
			if ssAnyStringMatches(e, re) {
				return true
			}
		}
	case pyObj:
		for _, kv := range x {
			if ssAnyStringMatches(kv.v, re) {
				return true
			}
		}
	}
	return false
}

// ssFossilProbe is the unlocked probe of _reconcile_sessionend_fossils: any
// SessionEnd/Stop command that runs measure.py collect / session-end-flush
// may be a fossil of ours (owned_hooks.apply_fossil_reconcile decides with
// the provenance ledger): that hands off. Nothing to do: no write, no notice.
func ssFossilProbe(c *ssCtx) {
	v, ok := ssReadSettingsChecked(c)
	if !ok || !ptQTruthy(v) {
		return
	}
	d, isObj := v.(pyObj)
	if !isObj {
		return // .get on a non-dict: swallowed there
	}
	hooks, isObj := ptQGet(d, "hooks", nil).(pyObj)
	if !isObj {
		return
	}
	match := func(s string) bool {
		if pyUnicodeRisky(s) {
			ptQFail("fossil_probe_unicode")
		}
		return pySearch(ssSessionEndCmdRe, s) != nil
	}
	for _, ev := range []string{"SessionEnd", "Stop"} {
		if ssAnyStringMatches(ptQGet(hooks, ev, nil), match) {
			ptQFail("hook_heal_sessionend_fossil")
		}
	}
}

// ---- stale plugin paths ----------------------------------------------------------------

var ssStaleRootRe = mustPy(`((?:[A-Za-z]:)?/[^"'\\]+/plugins/cache/[^/]+/token-optimizer/[^/]+)`, 0)

// ssFixStaleSettingsPaths is _fix_stale_settings_paths (Windows branch) up to
// the decision: no stale root is native (0); a rewrite (the write plus
// hook_provenance.record_rewrites) hands off.
func ssFixStaleSettingsPaths(c *ssCtx) int {
	if !ssIsRunningFromPluginCache(c) {
		return 0
	}
	settings, ok := ssSettingsReadForWrite(c)
	if !ok || len(settings) == 0 {
		return 0
	}
	text := pyDumps(settings, true, false)
	current := strings.ReplaceAll(ssInstallRoot(c), `\`, "/")
	norm := strings.ReplaceAll(text, `\\`, "/")
	if !strings.Contains(norm, "/plugins/cache/") || !strings.Contains(norm, "token-optimizer") {
		return 0
	}
	for _, m := range pyFindAll(ssStaleRootRe, norm) {
		root, _, _, _ := pyreGroup(m, 1)
		if root != current && strings.Contains(text, strings.ReplaceAll(root, "/", `\\`)) {
			ptQFail("stale_paths_rewrite")
		}
	}
	return 0
}

// ---- statusLine ----------------------------------------------------------------------------

var (
	ssStatuslineJSRe   = mustPy(`(['"])([^'"]*statusline\.js)\1|([^\s'"]*statusline\.js)`, 0)
	ssStatuslineSplit  = mustPy(`[\\/]`, 0)
	ssStatuslineMigrRe = mustPy(`(?:[A-Za-z]:)?/[^"'\\]+/plugins/cache/[^/]+/token-optimizer/[^"'\\]*statusline\.js`, 0)
)

// ssStatuslineJSInCommand is _statusline_js_in_command: rune offsets.
func ssStatuslineJSInCommand(cmd string) (start, end int, path string, ok bool) {
	if pyUnicodeRisky(cmd) {
		ptQFail("statusline_cmd_unicode")
	}
	m := pySearch(ssStatuslineJSRe, cmd)
	if m == nil {
		return 0, 0, "", false
	}
	if s, a, b, ok := pyreGroup(m, 2); ok {
		return a, b, s, true
	}
	s, a, b, _ := pyreGroup(m, 3)
	return a, b, s, true
}

// ssStatuslineCmdIsOurs is _statusline_cmd_is_ours.
func ssStatuslineCmdIsOurs(v any) bool {
	cmd, ok := v.(string)
	if !ok || !strings.Contains(cmd, "statusline.js") || !strings.Contains(cmd, "token-optimizer") {
		return false
	}
	_, _, p, found := ssStatuslineJSInCommand(cmd)
	if !found {
		return true
	}
	var parts []string
	for _, s := range pySplit(ssStatuslineSplit, ssPyLower(p)) {
		if s != "" {
			parts = append(parts, s)
		}
	}
	n := len(parts)
	if n < 2 || parts[n-1] != "statusline.js" {
		return false
	}
	if parts[n-2] == "token-optimizer" {
		return true
	}
	return n >= 3 && parts[n-2] == "scripts" && parts[n-3] == "token-optimizer"
}

// ssIsRelativeTo is PureWindowsPath.is_relative_to (case-insensitive parts).
func ssIsRelativeTo(p, base string) bool {
	lp, lb := strings.ToLower(p), strings.TrimRight(strings.ToLower(base), `\`)
	return lp == lb || strings.HasPrefix(lp, lb+`\`)
}

// ssStableMarketplaceScriptPath is _stable_marketplace_script_path ("" = None).
func ssStableMarketplaceScriptPath(c *ssCtx, name string) string {
	parts := strings.Split(ssMeasurePy(c), `\`)
	idx := -1
	for i, p := range parts {
		if p == "cache" && i > 0 {
			idx = i
		}
	}
	if idx < 0 || idx+1 >= len(parts) {
		return ""
	}
	market := parts[idx+1]
	baseRaw := filepath.Join(c.env.claudeDir, "plugins", "marketplaces")
	if !ptQExists(baseRaw) {
		return "" // the strict resolve of a candidate under it raises
	}
	base := ssResolveLoose(baseRaw)
	cand := filepath.Join(base, market, "skills", "token-optimizer", "scripts", name)
	if !ptQExists(cand) {
		return ""
	}
	resolved, ok := ptResolveExisting(cand)
	if !ok {
		ptQFail("stable_script_resolve")
	}
	if !isFileFollow(resolved) || !ssIsRelativeTo(resolved, base) {
		return ""
	}
	return resolved
}

// ssGetStatuslinePath is _get_statusline_path.
func ssGetStatuslinePath(c *ssCtx) string {
	if ssIsRunningFromPluginCache(c) {
		if s := ssStableMarketplaceScriptPath(c, "statusline.js"); s != "" {
			return s
		}
	}
	return filepath.Join(filepath.Dir(ssMeasurePy(c)), "statusline.js")
}

// ssMigrateStatuslineToStable is _migrate_statusline_to_stable_path: (did
// it write, the exception that escapes it).
func ssMigrateStatuslineToStable(c *ssCtx) (bool, error) {
	if !ssIsRunningFromPluginCache(c) {
		return false, nil
	}
	stable := ssStableMarketplaceScriptPath(c, "statusline.js")
	if stable == "" {
		return false, nil
	}
	settings, ok := ssSettingsReadForWrite(c)
	if !ok || len(settings) == 0 {
		return false, nil
	}
	slv := ptQGet(settings, "statusLine", nil)
	if !ptQTruthy(slv) {
		slv = pyObj{}
	}
	sl, isObj := slv.(pyObj)
	if !isObj {
		return false, ssNoAttr(slv, "get")
	}
	cv := ptQGet(sl, "command", "")
	cmd, isStr := cv.(string)
	if !isStr {
		switch cv.(type) {
		case []any, pyObj, nil:
			return false, nil // falsy, or `in` on a container: no match
		}
		if !ptQTruthy(cv) {
			return false, nil
		}
		return false, ssPyExc{"argument of type '" + ssPyTypeName(cv) + "' is not iterable"}
	}
	if cmd == "" || !strings.Contains(cmd, "statusline.js") || !strings.Contains(cmd, "token-optimizer") {
		return false, nil
	}
	if pyUnicodeRisky(cmd) {
		ptQFail("statusline_cmd_unicode")
	}
	m := pySearch(ssStatuslineMigrRe, strings.ReplaceAll(cmd, `\`, "/"))
	if m == nil {
		return false, nil
	}
	rs := []rune(cmd)
	old := string(rs[m.Index : m.Index+m.Length])
	if old == stable {
		return false, nil
	}
	var newCmd string
	if strings.Contains(cmd, `\`) {
		newCmd = string(rs[:m.Index]) + stable + string(rs[m.Index+m.Length:])
	} else {
		newCmd = strings.ReplaceAll(cmd, old, stable)
	}
	if newCmd == cmd {
		return false, nil
	}
	ns := pyObjSet(ssObjCopy(settings), "statusLine", pyObjSet(ssObjCopy(sl), "command", newCmd))
	return ssWriteSettingsAtomic(c, ns), nil
}

// ssExpandUser is os.path.expanduser on Windows ("~user" hands off).
func ssExpandUser(c *ssCtx, p string) string {
	if !strings.HasPrefix(p, "~") {
		return p
	}
	i := strings.IndexAny(p, `/\`)
	if i < 0 {
		i = len(p)
	}
	if i != 1 {
		ptQFail("expanduser_other_user")
	}
	home, ok := c.env.env("USERPROFILE")
	if !ok {
		hp, ok2 := c.env.env("HOMEPATH")
		if !ok2 {
			return p
		}
		hd, _ := c.env.env("HOMEDRIVE")
		home = hd + hp
	}
	return home + p[1:]
}

// ssNormAbs is os.path.normcase(os.path.abspath(p)).
func ssNormAbs(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		ptQFail("abspath")
	}
	return strings.ReplaceAll(ssPyLower(a), "/", `\`)
}

// ssHealDanglingStatusline is _heal_dangling_statusline (every exception is
// swallowed there: false).
func ssHealDanglingStatusline(c *ssCtx) bool {
	if c.lean {
		return false
	}
	settings, ok := ssSettingsReadForWrite(c)
	if !ok || len(settings) == 0 {
		return false
	}
	sl, isObj := ptQGet(settings, "statusLine", nil).(pyObj)
	if !isObj {
		return false
	}
	cv := ptQGet(sl, "command", nil)
	if !ssStatuslineCmdIsOurs(cv) {
		return false
	}
	cmd := cv.(string)
	start, end, old, found := ssStatuslineJSInCommand(cmd)
	if !found {
		return false
	}
	ours := ssGetStatuslinePath(c)
	if ours == "" || !isFileFollow(ours) {
		return false
	}
	if strings.ContainsRune(old, 0) {
		return false // abspath raises ValueError: swallowed
	}
	if ssNormAbs(old) == ssNormAbs(ours) {
		return false
	}
	if isFileFollow(ssExpandUser(c, old)) {
		return false
	}
	rs := []rune(cmd)
	newCmd := string(rs[:start]) + ours + string(rs[end:])
	prevQuote := start > 0 && (rs[start-1] == '\'' || rs[start-1] == '"')
	if !prevQuote && strings.IndexFunc(ours, isPySpace) >= 0 {
		newCmd = string(rs[:start]) + "'" + ours + "'" + string(rs[end:])
	}
	ns := pyObjSet(ssObjCopy(settings), "statusLine", pyObjSet(ssObjCopy(sl), "command", newCmd))
	return ssWriteSettingsAtomic(c, ns)
}

// ---- malformed hook commands (hook_heal + hook_provenance) -----------------------------

const ssCurrentResolver = `D="$(ls -d "${D%[/\\]*}"/*/ 2>/dev/null | grep -E "/[0-9]+[.][0-9]+[.][0-9]+/$" | sort -V | tail -n1)"`

var ssTOScriptNames = []string{"measure.py", "read_cache.py", "bash_hook.py", "archive_result.py", "context_intel.py"}

// ssLooksMalformed is hook_provenance.looks_malformed(command, darwin=False).
func ssLooksMalformed(cmd string) bool {
	probe := strings.Replace(cmd, ssCurrentResolver, `D=""`, 1)
	return strings.Contains(probe, "$(") || strings.Contains(probe, "`")
}

func ssSha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ssProvLedger is what Provenance.__init__ takes from load_ledger.
type ssProvLedger struct {
	status   string // ok, missing, unreadable, corrupt
	recorded map[string]bool
	seeded   bool
	reported map[string]bool
}

func ssRecordsOK(v any) bool {
	d, ok := v.(pyObj)
	if !ok {
		return false
	}
	for _, kv := range d {
		entries, ok := kv.v.(pyObj)
		if !ok {
			return false
		}
		for _, e := range entries {
			if _, ok := e.v.(pyObj); !ok {
				return false
			}
		}
	}
	return true
}

// ssLoadLedger is hook_provenance.load_ledger plus the per-key views.
func ssLoadLedger(path, key string) ssProvLedger {
	out := ssProvLedger{recorded: map[string]bool{}, reported: map[string]bool{}}
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			out.status = "missing"
		} else {
			out.status = "unreadable"
		}
		return out
	}
	if !st.Mode().IsRegular() {
		out.status = "unreadable"
		return out
	}
	f := ptQReadJSON(path, false)
	switch f.state {
	case ptQFileReadError, ptQFileNotRegular, ptQFileMissing:
		out.status = "unreadable"
		return out
	case ptQFileBadUTF8, ptQFileBadJSON:
		out.status = "corrupt"
		return out
	}
	data, isObj := f.v.(pyObj)
	if isObj {
		if n, ok := ptQGet(data, "version", nil).(json.Number); ok && pyNumberIsInt(n) && pyIntRepr(n) != "1" {
			out.status = "unreadable"
			return out
		}
	}
	valid := isObj && ssPyEqual(ptQGet(data, "version", nil), json.Number("1")) &&
		ssRecordsOK(ptQGet(data, "files", nil)) && ssRecordsOK(ptQGet(data, "contexts", pyObj{}))
	if valid {
		_, ok1 := ptQGet(data, "contexts_seeded", pyObj{}).(pyObj)
		_, ok2 := ptQGet(data, "seeded", pyObj{}).(pyObj)
		rep, ok3 := ptQGet(data, "reported", pyObj{}).(pyObj)
		valid = ok1 && ok2 && ok3
		if valid {
			for _, kv := range rep {
				list, ok := kv.v.([]any)
				if !ok {
					valid = false
					break
				}
				for _, d := range list {
					if _, ok := d.(string); !ok {
						valid = false
					}
				}
			}
		}
	}
	if !valid {
		out.status = "corrupt"
		return out
	}
	out.status = "ok"
	if recs, ok := ptQGet(ptQGet(data, "contexts", pyObj{}).(pyObj), key, pyObj{}).(pyObj); ok {
		for _, kv := range recs {
			out.recorded[kv.k] = true
		}
	}
	_, out.seeded = pyObjGet(ptQGet(data, "contexts_seeded", pyObj{}).(pyObj), key)
	if list, ok := ptQGet(ptQGet(data, "reported", pyObj{}).(pyObj), key, []any{}).([]any); ok {
		for _, d := range list {
			out.reported[d.(string)] = true
		}
	}
	return out
}

// ssLedgerHasPending is hook_provenance.has_pending.
func ssLedgerHasPending(ledger string) bool {
	ents, err := os.ReadDir(ledger + ".pending")
	if err != nil {
		return false
	}
	for _, e := range ents {
		n := e.Name()
		if len(n) != 64 || strings.Trim(n, "0123456789abcdef") != "" {
			continue
		}
		if e.Type().IsRegular() {
			return true
		}
	}
	return false
}

// ssLiveHookCommands is hook_provenance._hook_commands(hooks_json).
func ssLiveHookCommands(hj string) []string {
	text, err := ssReadText(hj)
	if err != nil {
		return nil
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return nil
	}
	d, _ := v.(pyObj)
	hooks, _ := ptQGet(d, "hooks", nil).(pyObj)
	var out []string
	for _, ev := range hooks {
		groups, _ := ev.v.([]any)
		for _, g := range groups {
			grp, ok := g.(pyObj)
			if !ok {
				continue
			}
			hv := ptQGet(grp, "hooks", nil)
			if !ptQTruthy(hv) {
				continue
			}
			list, ok := hv.([]any)
			if !ok {
				if _, isStr := hv.(string); isStr {
					continue
				}
				if _, isObj := hv.(pyObj); isObj {
					continue
				}
				ptQFail("plugin_hooks_not_iterable")
			}
			for _, h := range list {
				ho, ok := h.(pyObj)
				if !ok {
					continue
				}
				if s, ok := ptQGet(ho, "command", nil).(string); ok && s != "" {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// ssFixMalformedHookCommands is _fix_malformed_hook_commands for the case
// with nothing to remove, report or seed (0). A removal, a template proof, a
// first report of an unproven command of ours and every ledger write (first
// seeding, a pending queue, a reset) hand off.
func ssFixMalformedHookCommands(c *ssCtx) int {
	sp := ssSettingsPath(c)
	if !ptQExists(sp) {
		return 0
	}
	dest := ssResolveLoose(sp)
	f := ptQReadJSON(dest, true)
	if f.state != ptQFileOK {
		return 0
	}
	cur, isObj := f.v.(pyObj)
	if !isObj {
		return 0
	}
	hooks, isObj := ptQGet(cur, "hooks", nil).(pyObj)
	if !isObj || len(hooks) == 0 {
		return 0
	}
	ledgerPath := filepath.Join(ssHealDir(c), "hook_provenance.json")
	key := strings.ReplaceAll(ssPyLower(dest), "/", `\`)
	ledger := ssLoadLedger(ledgerPath, key)

	var current map[string]bool
	var roots []string
	provInit := func() {
		if current != nil {
			return
		}
		current = map[string]bool{}
		install := ssInstallRoot(c)
		roots = []string{install, strings.ReplaceAll(install, `\`, "/")}
		if hj := ssFindPluginHooksJSON(c); hj != "" {
			setup := filepath.Dir(filepath.Dir(hj))
			roots = append(roots, setup, strings.ReplaceAll(setup, `\`, "/"))
			for _, t := range ssLiveHookCommands(hj) {
				current[ssResolveHookCommand(t, setup)] = true
			}
		}
	}
	// unproven is a malformed command no proof covers: Provenance.finish
	// reports it once when it names one of our scripts.
	unproven := func(cmd string) {
		digest := ssSha256Hex(cmd)
		if ledger.status == "unreadable" || ledger.reported[digest] {
			return
		}
		for _, n := range ssTOScriptNames {
			if strings.Contains(cmd, n) {
				ptQFail("malformed_hooks_report_unproven")
			}
		}
	}
	for _, ev := range hooks {
		groups, isList := ev.v.([]any)
		if !isList {
			continue
		}
		for _, g := range groups {
			grp, isObj := g.(pyObj)
			if !isObj {
				continue
			}
			entries, isList := ptQGet(grp, "hooks", []any{}).([]any)
			if !isList {
				continue
			}
			for _, h := range entries {
				ho, isObj := h.(pyObj)
				if !isObj {
					continue
				}
				cmd, isStr := ptQGet(ho, "command", "").(string)
				if !isStr || cmd == "" || !ssLooksMalformed(cmd) {
					continue // KEEP
				}
				provInit()
				if current[cmd] {
					continue // what setup_all_hooks writes now
				}
				matcher, mOK := ptQGet(grp, "matcher", "").(string)
				tv := ptQGet(ho, "type", nil)
				_, tStr := tv.(string)
				if !mOK || (tv != nil && !tStr) {
					unproven(cmd) // no writable context: never proven
					continue
				}
				for _, r := range roots {
					if strings.Contains(cmd, r) {
						ptQFail("malformed_hooks_template_proof")
					}
				}
				if ledger.status == "ok" {
					ctx := pyDumps([]any{ev.k, matcher, tv, cmd}, true, false)
					if ledger.recorded[ssSha256Hex(ctx)] {
						ptQFail("malformed_hooks_remove")
					}
				}
				unproven(cmd)
			}
		}
	}
	// Provenance.finish with no reports.
	if ledger.status == "unreadable" {
		return 0
	}
	if ledger.seeded && ledger.status == "ok" && !ssLedgerHasPending(ledgerPath) {
		return 0
	}
	ptQFail("malformed_hooks_ledger_write")
	return 0
}
