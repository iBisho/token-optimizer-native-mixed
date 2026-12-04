package main

// ss_settings_heal.go: the settings.json self-heal (lifecycle.py
// _maybe_self_heal_settings 4600 and its _settings_* helpers 4128-4345) and
// the secret-free snapshot it keeps (skills/token-optimizer/scripts/
// settings_backup.py: scrub, update_highwater, read_highwater, read_meta,
// migrate_to_secret_free).
//
// The healthy sighting (the steady state: settings.json holds a user key) is
// native: the migration pass over the heal dir, tombstones of keys a restore
// put back and the user removed again, the high-water snapshot and
// last_healthy.json. The restore of a wiped file (wipe residue with keys the
// snapshot still has) hands off. An exception Python's blanket except
// swallows (UnicodeDecodeError, AttributeError, TypeError in a helper that
// does not catch it) aborts the heal through ssHealAbort.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// ssHealAbort is an exception that escapes to _maybe_self_heal_settings'
// `except Exception: pass`.
type ssHealAbort struct{}

func ssHealAbortNow() { panic(ssHealAbort{}) }

var (
	errSsTextOS     = errors.New("OSError")
	errSsTextDecode = errors.New("UnicodeDecodeError")
)

// ssReadText is Path.read_text(encoding="utf-8") (universal newlines).
func ssReadText(p string) (string, error) {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return "", errSsTextOS
	}
	if st.Size() > ptQMaxJSONFile {
		ptQFail("heal_file_too_large")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", errSsTextOS
	}
	if !utf8.Valid(b) {
		return "", errSsTextDecode
	}
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n"), nil
}

// ssJSONLoads is json.loads: (value, ok); ok=false is a JSONDecodeError.
func ssJSONLoads(s string) (any, bool) {
	v, err := pyJSONLoads(s)
	if err != nil {
		if errors.Is(err, errPyJSONDecode) {
			return nil, false
		}
		ptQFail("json_this_port_cannot_judge")
	}
	return v, true
}

// ---- heal dir files -------------------------------------------------------------

// ssHealDir is _settings_heal_dir(): CONFIG_DIR/settings_heal.
func ssHealDir(c *ssCtx) string {
	return filepath.Join(filepath.Dir(c.env.configPath()), "settings_heal")
}

// ssHealEnsureDir is _settings_heal_ensure_dir ("" = None). The chmod 0o700
// only clears a read-only attribute on Windows, which a directory never has
// here.
func ssHealEnsureDir(c *ssCtx) string {
	d := ssHealDir(c)
	if err := os.MkdirAll(d, 0o777); err != nil {
		return ""
	}
	return d
}

// ssHealWriteSecure is _settings_write_file_secure: mkstemp(".heal-", ".tmp")
// beside the target, a text-mode write (CRLF), os.replace.
func ssHealWriteSecure(p, content string) bool {
	d := filepath.Dir(p)
	if err := os.MkdirAll(d, 0o777); err != nil {
		return false
	}
	tmp, err := os.CreateTemp(d, ".heal-*.tmp")
	if err != nil {
		return false
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(strings.ReplaceAll(content, "\n", "\r\n"))
	cerr := tmp.Close()
	if werr == nil && cerr == nil {
		if err := os.Rename(name, p); err == nil {
			return true
		}
	}
	_ = os.Remove(name)
	return false
}

// ssHealLog is _settings_heal_log(action, **fields): the 1000-line cap, then
// one appended JSON line (ensure_ascii=False, text mode).
func ssHealLog(c *ssCtx, action string, fields pyObj) {
	d := ssHealEnsureDir(c)
	if d == "" {
		return
	}
	entry := pyObj{{"timestamp", ptPyNowISO(time.Now())}, {"action", action}}
	entry = append(entry, fields...)
	logPath := filepath.Join(d, "heal_log.jsonl")
	if isFileFollow(logPath) {
		text, err := ssReadText(logPath)
		if err == errSsTextDecode {
			ssHealAbortNow() // UnicodeDecodeError is not caught there
		}
		if err == nil {
			lines := strings.Split(pyStrip(text), "\n")
			if len(lines) > 1000 {
				ssHealWriteSecure(logPath, strings.Join(lines[len(lines)-500:], "\n")+"\n")
			}
		}
	}
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	if err != nil {
		return
	}
	_, _ = f.WriteString(pyDumps(entry, false, false) + "\r\n")
	_ = f.Close()
}

// ssStrSet is set(v) for a decoded JSON value whose elements must be str
// (anything else aborts the heal or hands off).
func ssStrSet(v any) map[string]bool {
	out := map[string]bool{}
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				switch e.(type) {
				case []any, pyObj:
					ssHealAbortNow() // unhashable: TypeError
				}
				ptQFail("heal_key_set_non_str")
			}
			out[s] = true
		}
	case string:
		for _, r := range x {
			out[string(r)] = true
		}
	case pyObj:
		for _, kv := range x {
			out[kv.k] = true
		}
	default:
		ssHealAbortNow() // not iterable: TypeError
	}
	return out
}

// ssHealReadRestoredKeys is _settings_read_restored_keys.
func ssHealReadRestoredKeys(c *ssCtx) map[string]bool {
	p := filepath.Join(ssHealDir(c), "heal_log.jsonl")
	if !isFileFollow(p) {
		return nil
	}
	text, err := ssReadText(p)
	if err == errSsTextDecode {
		ssHealAbortNow()
	}
	if err != nil {
		return nil
	}
	lines := strings.Split(pyStrip(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if pyStrip(lines[i]) == "" {
			continue
		}
		v, ok := ssJSONLoads(lines[i])
		if !ok {
			return nil
		}
		entry, isObj := v.(pyObj)
		if !isObj {
			ssHealAbortNow() // .get on a non-dict
		}
		if a, ok := ptQGet(entry, "action", nil).(string); ok && a == "restore" {
			return ssStrSet(ptQGet(entry, "restored_keys", []any{}))
		}
	}
	return nil
}

// ssHealReadTombstones is _settings_read_tombstones.
func ssHealReadTombstones(c *ssCtx) map[string]bool {
	p := filepath.Join(ssHealDir(c), "tombstones.json")
	if !isFileFollow(p) {
		return map[string]bool{}
	}
	text, err := ssReadText(p)
	if err == errSsTextDecode {
		ssHealAbortNow()
	}
	if err != nil {
		return map[string]bool{}
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return map[string]bool{}
	}
	if d, isObj := v.(pyObj); isObj {
		return ssStrSet(ptQGet(d, "tombstoned_keys", []any{}))
	}
	return map[string]bool{}
}

// ssHealWriteTombstone is _settings_write_tombstone(key).
func ssHealWriteTombstone(c *ssCtx, key string) {
	d := ssHealEnsureDir(c)
	if d == "" {
		return
	}
	p := filepath.Join(d, "tombstones.json")
	existing := map[string]bool{}
	if isFileFollow(p) {
		text, err := ssReadText(p)
		if err == errSsTextDecode {
			ssHealAbortNow()
		}
		if err != nil {
			return
		}
		v, ok := ssJSONLoads(text)
		if !ok {
			return
		}
		if o, isObj := v.(pyObj); isObj {
			existing = ssStrSet(ptQGet(o, "tombstoned_keys", []any{}))
		}
	}
	existing[key] = true
	ssHealWriteSecure(p, pyDumpsIndent(pyObj{
		{"tombstoned_keys", ssSortedList(existing)},
		{"updated", ptPyNowISO(time.Now())},
	}, true)+"\n")
}

func ssSetSortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func ssSortedList(set map[string]bool) []any {
	keys := ssSetSortedKeys(set)
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = k
	}
	return out
}

func ssStrList(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// ---- the scrub (settings_backup) ----------------------------------------------------

var (
	ssDropKeys = map[string]bool{"env": true, "apiKeyHelper": true, "awsAuthRefresh": true,
		"awsCredentialExport": true, "otelHeadersHelper": true}
	ssSafeKeys = map[string]bool{"hooks": true, "keybindings": true, "authors": true, "author": true}
	ssMCPDrop  = map[string]bool{"env": true, "headers": true, "headersHelper": true, "apiKeyHelper": true}
	ssSecretRe = mustPy(`token|secret|key|password|credential|auth`, reI)
)

// ssScrubber carries one scrub's _Stats and the redaction state.
type ssScrubber struct {
	c        *ssCtx
	withheld []string
	partial  []string
	values   int
	ready    bool
}

// flagged is settings_backup._flagged.
func (s *ssScrubber) flagged(text string) bool {
	if text == "" {
		return false
	}
	if !s.ready {
		// credential_patterns._custom_state(): the first one of the process
		// writes redact-patterns-status.json.
		if !ptRedactStatusSure() {
			ptQFail("redact_status_unsure")
		}
		ssQRedactOnce(s.c.env)
		s.c.env.redactStatus()
		s.ready = true
	}
	red, ok := redactCredentials(text, false)
	if !ok {
		ptQFail("settings_scrub_redact_unsure")
	}
	if red != text {
		return true
	}
	return rdMayContainCredentials(text) && ssScanForCredentials(text)
}

// ssScanForCredentials is bool(credential_patterns.scan_for_credentials(text)).
func ssScanForCredentials(text string) bool {
	e, err := rdEngineGet()
	if err != nil {
		ptQFail("redact_engine")
	}
	custom, why := rdCustomCached()
	if why != "" {
		ptQFail("redact_custom_unsure")
	}
	ordered := append(append([]rdPattern{}, custom.patterns...), e.pats...)
	hit := func(seg string) bool {
		for i := range ordered {
			if pySearch(ordered[i].re, seg) != nil {
				return true
			}
		}
		return false
	}
	for _, line := range pySplitlines(text) {
		rs := []rune(line)
		ms, err := pyreFindAllRunes(e.placeholder, rs)
		if err != nil {
			ptQFail("redact_placeholder_scan")
		}
		last := 0
		var segments []string
		for _, m := range ms {
			if m.Index > last {
				segments = append(segments, string(rs[last:m.Index]))
			}
			ph := m.String()
			interior := ph[len(rdPlaceholderOpen) : len(ph)-1]
			for i := range ordered {
				if m2 := pySearch(ordered[i].re, interior); m2 != nil &&
					!(ordered[i].label == interior && m2.String() == interior) {
					return true
				}
			}
			last = m.Index + m.Length
		}
		if last < len(rs) {
			segments = append(segments, string(rs[last:]))
		}
		for _, seg := range segments {
			if hit(seg) {
				return true
			}
		}
	}
	return false
}

func (s *ssScrubber) secretName(name string) bool {
	return !ssSafeKeys[name] && pySearch(ssSecretRe, name) != nil
}

func ssIsStr(v any) bool { _, ok := v.(string); return ok }

// tree is _tree: (copy, dropped).
func (s *ssScrubber) tree(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		if s.flagged(x) {
			s.values++
			return nil, true
		}
		return x, false
	case pyObj:
		out := pyObj{}
		for _, kv := range x {
			if s.flagged(kv.k) || (s.secretName(kv.k) && ssIsStr(kv.v)) {
				s.values++
				continue
			}
			if kept, drop := s.tree(kv.v); !drop {
				out = append(out, pyKV{kv.k, kept})
			}
		}
		return out, false
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			if kept, drop := s.tree(e); !drop {
				out = append(out, kept)
			}
		}
		return out, false
	}
	return v, false
}

// args is _args.
func (s *ssScrubber) args(args []any) []any {
	out := make([]any, 0, len(args))
	skip := false
	for _, a := range args {
		as, isStr := a.(string)
		if skip {
			skip = false
			if !(isStr && strings.HasPrefix(as, "-")) {
				s.values++
				continue
			}
		}
		if isStr && strings.HasPrefix(as, "-") && !strings.Contains(as, "=") && s.secretName(strings.TrimLeft(as, "-")) {
			s.values++
			skip = true
			continue
		}
		kept, drop := s.tree(a)
		if drop {
			if n := len(out); n > 0 {
				if prev, ok := out[n-1].(string); ok && strings.HasPrefix(prev, "-") && !strings.Contains(prev, "=") {
					out = out[:n-1]
				}
			}
			continue
		}
		out = append(out, kept)
	}
	return out
}

// mcp is _mcp.
func (s *ssScrubber) mcp(v any) (any, bool) {
	x, ok := v.(pyObj)
	if !ok {
		return s.tree(v)
	}
	out := pyObj{}
	for _, kv := range x {
		cfg, isObj := kv.v.(pyObj)
		if !isObj {
			if kept, drop := s.tree(kv.v); !drop {
				out = append(out, pyKV{kv.k, kept})
			}
			continue
		}
		server := pyObj{}
		for _, f := range cfg {
			if ssMCPDrop[f.k] {
				s.values++
				continue
			}
			if list, isList := f.v.([]any); f.k == "args" && isList {
				server = append(server, pyKV{f.k, s.args(list)})
				continue
			}
			var kept any
			drop := true
			if !(s.secretName(f.k) && ssIsStr(f.v)) {
				kept, drop = s.tree(f.v)
			}
			if drop {
				s.values++ // a flagged string was counted by _tree too (Python quirk)
			} else {
				server = append(server, pyKV{f.k, kept})
			}
		}
		out = append(out, pyKV{kv.k, server})
	}
	return out, false
}

// hooks is _hooks.
func (s *ssScrubber) hooks(v any) (any, bool) {
	clean, drop := s.tree(v)
	if drop {
		return nil, true
	}
	d, ok := clean.(pyObj)
	if !ok {
		return clean, false
	}
	out := pyObj{}
	for _, kv := range d {
		groups, _ := kv.v.([]any)
		var kept []any
		for _, g := range groups {
			grp, isObj := g.(pyObj)
			var entries []any
			isList := false
			if isObj {
				entries, isList = ptQGet(grp, "hooks", nil).([]any)
			}
			if !isList {
				kept = append(kept, g)
				continue
			}
			good := make([]any, 0, len(entries))
			for _, e := range entries {
				if eo, ok := e.(pyObj); ok {
					t, _ := ptQGet(eo, "type", nil).(string)
					if t == "command" && !ssIsStr(ptQGet(eo, "command", nil)) {
						continue
					}
				}
				good = append(good, e)
			}
			if len(good) > 0 {
				kept = append(kept, pyObjSet(ssObjCopy(grp), "hooks", good))
			}
		}
		if len(kept) > 0 {
			out = append(out, pyKV{kv.k, kept})
		}
	}
	return out, false
}

// ssScrub is settings_backup.scrub(data): (clean, stats).
func ssScrub(c *ssCtx, data any) (pyObj, *ssScrubber) {
	s := &ssScrubber{c: c}
	clean := pyObj{}
	d, ok := data.(pyObj)
	if !ok {
		return clean, s
	}
	for _, kv := range d {
		if ssDropKeys[kv.k] || s.secretName(kv.k) || s.flagged(kv.k) {
			s.withheld = append(s.withheld, kv.k)
			continue
		}
		before := s.values
		var kept any
		var drop bool
		switch kv.k {
		case "mcpServers", "_disabledMcpServers":
			kept, drop = s.mcp(kv.v)
		case "hooks":
			kept, drop = s.hooks(kv.v)
		default:
			kept, drop = s.tree(kv.v)
			if kv.k == "statusLine" && !drop {
				ko, isObj := kept.(pyObj)
				if !isObj || !ssIsStr(ptQGet(ko, "command", nil)) {
					drop = true
				}
			}
		}
		if drop {
			s.withheld = append(s.withheld, kv.k)
			continue
		}
		if s.values > before {
			s.partial = append(s.partial, kv.k)
		}
		clean = append(clean, pyKV{kv.k, kept})
	}
	return clean, s
}

// ssBackupDump is settings_backup._dump.
func ssBackupDump(v any) string { return pyDumpsIndent(v, false) + "\n" }

// ssBackupMeta is settings_backup._meta(clean, stats, timestamp).
func ssBackupMeta(clean pyObj, s *ssScrubber, timestamp any) pyObj {
	keys := make([]string, len(clean))
	for i, kv := range clean {
		keys[i] = kv.k
	}
	sort.Strings(keys)
	withheld := append([]string{}, s.withheld...)
	sort.Strings(withheld)
	partial := append([]string{}, s.partial...)
	sort.Strings(partial)
	if !ptQTruthy(timestamp) {
		timestamp = ptPyNowISO(time.Now())
	}
	return pyObj{
		{"key_count", json.Number(itoa(len(clean)))},
		{"key_set", ssStrList(keys)},
		{"withheld_keys", ssStrList(withheld)},
		{"scrubbed_in", ssStrList(partial)},
		{"timestamp", timestamp},
	}
}

// ssHealReadHighwaterRaw is _settings_read_highwater (nil = None).
func ssHealReadHighwaterRaw(c *ssCtx) pyObj {
	p := filepath.Join(ssHealDir(c), "highwater.json")
	if !isFileFollow(p) {
		return nil
	}
	text, err := ssReadText(p)
	if err == errSsTextDecode {
		ssHealAbortNow() // a ValueError that is not JSONDecodeError escapes
	}
	if err != nil {
		return nil
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return nil
	}
	d, _ := v.(pyObj)
	return d
}

// ssReadHighwater is settings_backup.read_highwater (nil = None).
func ssReadHighwater(c *ssCtx) pyObj {
	raw := ssHealReadHighwaterRaw(c)
	if raw == nil {
		return nil
	}
	clean, _ := ssScrub(c, raw)
	return clean
}

// ssReadMeta is settings_backup.read_meta.
func ssReadMeta(c *ssCtx) pyObj {
	text, err := ssReadText(filepath.Join(ssHealDir(c), "highwater.meta.json"))
	if err != nil {
		return pyObj{}
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return pyObj{}
	}
	if d, isObj := v.(pyObj); isObj {
		return d
	}
	return pyObj{}
}

// ssUpdateHighwater is settings_backup.update_highwater: true when written.
func ssUpdateHighwater(c *ssCtx, data pyObj) bool {
	clean, stats := ssScrub(c, data)
	if len(clean) == 0 {
		return false
	}
	d := ssHealEnsureDir(c)
	if d == "" {
		return false
	}
	if existing := ssReadHighwater(c); existing != nil {
		grows := len(clean) > len(existing)
		superset := true
		for _, kv := range existing {
			if !ssObjHas(clean, kv.k) {
				superset = false
				break
			}
		}
		refreshes := superset && !ssPyEqual(clean, existing)
		if !grows && !refreshes {
			return false
		}
	}
	if !ssHealWriteSecure(filepath.Join(d, "highwater.json"), ssBackupDump(clean)) {
		return false
	}
	ssHealWriteSecure(filepath.Join(d, "highwater.meta.json"), ssBackupDump(ssBackupMeta(clean, stats, nil)))
	return true
}

// ssScrubFile is settings_backup._scrub_file: (items dropped, stats, done).
func ssScrubFile(c *ssCtx, p string) (int, *ssScrubber, bool) {
	text, err := ssReadText(p)
	if err != nil {
		return 0, nil, false
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return 0, nil, false
	}
	data, isObj := v.(pyObj)
	if !isObj {
		return 0, nil, false
	}
	clean, stats := ssScrub(c, data)
	if ssPyEqual(clean, data) {
		return 0, stats, true // the chmod 0o600 is a no-op on Windows
	}
	if !ssHealWriteSecure(p, ssBackupDump(clean)) {
		return 0, nil, false
	}
	return len(stats.withheld) + stats.values, stats, true
}

// ssMigrateToSecretFree is settings_backup.migrate_to_secret_free.
func ssMigrateToSecretFree(c *ssCtx) {
	healDir := ssHealDir(c)
	if !isDirFollow(healDir) {
		return
	}
	targets := []string{filepath.Join(healDir, "highwater.json")}
	backups := filepath.Join(healDir, "backups")
	if isDirFollow(backups) {
		ents, _ := os.ReadDir(backups)
		var found []string
		for _, e := range ents {
			// Path.glob("settings.json*") matches case-insensitively on Windows.
			if strings.HasPrefix(strings.ToLower(e.Name()), "settings.json") {
				p := filepath.Join(backups, e.Name())
				if isFileFollow(p) {
					found = append(found, p)
				}
			}
		}
		sort.Slice(found, func(i, j int) bool { return strings.ToLower(found[i]) < strings.ToLower(found[j]) })
		targets = append(targets, found...)
	}
	changed := map[string]int{}
	var highStats *ssScrubber
	for _, p := range targets {
		if !isFileFollow(p) {
			continue
		}
		n, stats, done := ssScrubFile(c, p)
		if !done {
			continue
		}
		if filepath.Base(p) == "highwater.json" {
			highStats = stats
		}
		if n != 0 {
			rel, _ := filepath.Rel(healDir, p)
			changed[rel] = n
		}
	}
	meta := filepath.Join(healDir, "highwater.meta.json")
	if _, ok := changed["highwater.json"]; ok && highStats != nil {
		func() {
			text, err := ssReadText(filepath.Join(healDir, "highwater.json"))
			if err != nil {
				return
			}
			cv, ok := ssJSONLoads(text)
			if !ok {
				return
			}
			var old any = pyObj{}
			if isFileFollow(meta) {
				mt, err := ssReadText(meta)
				if err != nil {
					return
				}
				if old, ok = ssJSONLoads(mt); !ok {
					return
				}
			}
			oo, isObj := old.(pyObj)
			clean, isClean := cv.(pyObj)
			if !isObj || !isClean {
				return // AttributeError / len() of a non-dict: caught there
			}
			ssHealWriteSecure(meta, ssBackupDump(ssBackupMeta(clean, highStats, ptQGet(oo, "timestamp", nil))))
		}()
	}
	if len(changed) > 0 {
		files := make([]string, 0, len(changed))
		total := 0
		for k, n := range changed {
			files = append(files, k)
			total += n
		}
		sort.Strings(files)
		ssHealLog(c, "migrate_secret_free", pyObj{
			{"files", ssStrList(files)},
			{"items_dropped", json.Number(itoa(total))},
		})
	}
}

// ---- the heal ------------------------------------------------------------------

// ssMachineWrittenKeys is measure._SETTINGS_MACHINE_WRITTEN_KEYS.
var ssMachineWrittenKeys = map[string]bool{
	"cleanupPeriodDays": true, "statusLine": true, "hooks": true, "compactInstructions": true,
	"mcpServers": true, "_disabledMcpServers": true, "env": true, "enabledPlugins": true,
}

func ssHasUserKeys(d pyObj) bool {
	for _, kv := range d {
		if !ssMachineWrittenKeys[kv.k] {
			return true
		}
	}
	return false
}

// ssHealDisabled is settings_backup.heal_disabled.
func ssHealDisabled(c *ssCtx) bool {
	v, _ := c.env.env("TOKEN_OPTIMIZER_SETTINGS_HEAL")
	switch ssPyLower(pyStrip(v)) {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

// ssPyLower is str.lower() where Go's mapping agrees (U+0130 hands off).
func ssPyLower(s string) string {
	if !ptQASCII(s) && strings.ContainsRune(s, 0x130) {
		ptQFail("str_lower_dotted_capital_i")
	}
	return strings.ToLower(s)
}

// ssMaybeSelfHealSettings is _maybe_self_heal_settings (its blanket except:
// ssHealAbort is recovered by the caller).
func ssMaybeSelfHealSettings(c *ssCtx) {
	healDir := ssHealEnsureDir(c)
	if healDir == "" {
		return
	}
	ssMigrateToSecretFree(c)
	if ssHealDisabled(c) {
		return
	}
	v, ok := ssReadSettingsChecked(c)
	data, isObj := v.(pyObj)
	if !ok || !isObj {
		return
	}
	if ssHasUserKeys(data) {
		restored := ssHealReadRestoredKeys(c)
		for _, k := range ssSetSortedKeys(restored) {
			if !ssObjHas(data, k) {
				ssHealWriteTombstone(c, k)
			}
		}
		if ssUpdateHighwater(c, data) {
			kept := ssReadMeta(c)
			ssHealLog(c, "snapshot", pyObj{
				{"key_count", ptQGet(kept, "key_count", nil)},
				{"key_set", ptQGet(kept, "key_set", nil)},
				{"withheld_keys", ptQGet(kept, "withheld_keys", nil)},
			})
		}
		ssHealWriteSecure(filepath.Join(healDir, "last_healthy.json"), pyDumps(pyObj{
			{"timestamp", ptPyNowISO(time.Now())},
			{"key_count", json.Number(itoa(len(data)))},
		}, true, false)+"\n")
		return
	}
	// Wipe residue (only machine-written keys, or {}).
	highwater := ssReadHighwater(c)
	if len(highwater) == 0 {
		return
	}
	tombstones := ssHealReadTombstones(c)
	for _, kv := range highwater {
		if !ssObjHas(data, kv.k) && !tombstones[kv.k] {
			ptQFail("settings_heal_restore")
		}
	}
}
