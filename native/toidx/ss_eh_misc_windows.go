//go:build windows

package main

// ss_eh_misc_windows.go: the housekeeping blocks of run_ensure_health
// (skills/token-optimizer/scripts/_measure/lifecycle.py), registered with
// ssEHRegister:
//
//	subagent_cache   cache_policy._subagent_cache_session_start_lines   (ss_eh_misc_subagent_windows.go)
//	recs_fresh       cache_policy._recs_ensure_fresh                    (ss_eh_misc_subagent_windows.go)
//	baseline         audit._auto_capture_pristine_baseline (+ structural_ledger.session_start_tick)
//	dashboard_stale  the dashboard staleness check + _spawn_detached_dashboard_selfheal (ss_eh_misc_dashboard_windows.go)
//	sweep_leases     quality_archive.maybe_sweep_stale_leases            (ss_eh_misc_sweep_windows.go)
//	vscode           lifecycle._ensure_vscode_extension
//	win_welcome      the v52_windows_welcome_shown notice
//	v5_welcome       v5_welcome_shown + lifecycle._show_v5_welcome (to stderr)
//	data_migration   the CLAUDE_PLUGIN_DATA .migrated copy
//	tmp_cleanup      .settings-*.json and .checkpoint-*.md temp files older than an hour
//	prune            quality-cache-* (keep 10, 7 days) and read-cache/decisions/*.jsonl
//	update_check     the daily install.sh spawn (script installs only)
//	autoupdate_nudge the first-run auto-update tip
//
// Every block is fail-open like its Python try/except. The steady state is
// native; what is not (the structural-ledger tick, the pristine baseline
// capture, the opted-in subagent-cache automation, a due VS Code extension
// check) hands off with ptQFail before this port writes anything.

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

func init() {
	ssEHRegister("subagent_cache", ssEHSubagentCache)
	ssEHRegister("recs_fresh", ssEHRecsFresh)
	ssEHRegister("baseline", ssEHBaseline)
	ssEHRegister("dashboard_stale", ssEHDashboardStale)
	ssEHRegister("sweep_leases", ssEHSweepLeases)
	ssEHRegister("vscode", ssEHVSCode)
	ssEHRegister("win_welcome", ssEHWinWelcome)
	ssEHRegister("v5_welcome", ssEHV5Welcome)
	ssEHRegister("data_migration", ssEHDataMigration)
	ssEHRegister("tmp_cleanup", ssEHTmpCleanup)
	ssEHRegister("prune", ssEHPrune)
	ssEHRegister("update_check", ssEHUpdateCheck)
	ssEHRegister("autoupdate_nudge", ssEHAutoupdateNudge)
}

// Seams: tests replace them.
var (
	ssMiscNow   = time.Now        // time.time()
	ssMiscSpawn = stSpawnDetached // spawn_utils.spawn_detached (stdio DEVNULL)
	// ssMiscSpawnFlags is subprocess.Popen(argv, creationflags=flags, cwd,
	// env, stdout=stderr=out (nil: DEVNULL), stdin DEVNULL): the child pid.
	ssMiscSpawnFlags = ssWinSpawnFlags
	// ssMiscWhich is shutil.which(name) != None.
	ssMiscWhich = ssWinWhich
	// ssMiscSearchExe is CreateProcess's search for a bare program name.
	ssMiscSearchExe = ssWinSearchExe
)

// ssMiscAbort is raised where a Python exception escapes the helper into the
// block's own `except Exception: pass` (the block just stops).
type ssMiscAbort struct{}

func ssMiscAbortNow() { panic(ssMiscAbort{}) }

// ssMiscGuard runs fn with ssMiscAbort turned into a silent return.
func ssMiscGuard(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(ssMiscAbort); !ok {
				panic(r)
			}
		}
	}()
	fn()
}

func ssMiscNowS() float64 { return float64(ssMiscNow().UnixNano()) / 1e9 }

func ssMiscMtime(st os.FileInfo) float64 { return float64(st.ModTime().UnixNano()) / 1e9 }

// ssMiscBaseEnv is os.environ of the Python hook process.
func ssMiscBaseEnv(c *ssCtx) []string {
	if len(c.plan.env) > 0 {
		return append([]string(nil), c.plan.env...)
	}
	return os.Environ()
}

// ssMiscChildEnv is os.environ.copy() with TOKEN_OPTIMIZER_RUNTIME set, the
// hook marker popped and one token variable set (the recs / scan children).
func ssMiscChildEnv(c *ssCtx, tokenVar, token string) []string {
	env := setEnv(ssMiscBaseEnv(c), "TOKEN_OPTIMIZER_RUNTIME", "claude")
	env = unsetEnv(env, "TOKEN_OPTIMIZER_HOOK")
	return setEnv(env, tokenVar, token)
}

// ssMiscExists is Path.exists() (symlinks followed).
func ssMiscExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// ssMiscTouch is Path.touch(): create the file or refresh its times.
func ssMiscTouch(p string) error {
	now := time.Now()
	if err := os.Chtimes(p, now, now); err == nil {
		return nil
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return err
	}
	return f.Close()
}

// ssMiscRemoveFile is os.unlink: never removes a directory.
func ssMiscRemoveFile(p string) bool {
	if st, err := os.Lstat(p); err == nil && st.IsDir() {
		return false
	}
	return os.Remove(p) == nil
}

// ssMiscGlob is Path(dir).glob(prefix + "*" + suffix) on Windows (case
// insensitive), in os.scandir order. A missing directory yields nothing.
func ssMiscGlob(dir, prefix, suffix string) []string {
	entries, err := ptReadDirUnsorted(dir)
	if err != nil {
		return nil
	}
	lp, ls := strings.ToLower(prefix), strings.ToLower(suffix)
	var out []string
	for _, e := range entries {
		n := strings.ToLower(e.Name())
		if len(n) >= len(lp)+len(ls) && strings.HasPrefix(n, lp) && strings.HasSuffix(n, ls) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// ssMiscRandHex is os.urandom(n).hex().
func ssMiscRandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		ptQFail("os.urandom")
	}
	return hex.EncodeToString(b)
}

// ---- O_EXCL token locks (the subagent-cache scan lock, the recs refresh lock) ----------

// ssMiscReclaimStale is cache_policy._reclaim_stale_lock_file.
func ssMiscReclaimStale(lock string, stale, now float64) bool {
	seen, ok := ssWinStatKey(lock)
	if !ok {
		return true
	}
	if now-float64(seen.mtime)/1e9 < stale {
		return false
	}
	victim := lock + ".stale-" + ssMiscRandHex(6)
	if err := os.Rename(lock, victim); err != nil {
		return os.IsNotExist(err)
	}
	moved, ok := ssWinStatKey(victim)
	ours := ok && moved == seen // samestat + equal st_mtime_ns
	if !ours {
		_ = os.Link(victim, lock)
	}
	_ = os.Remove(victim)
	return ours
}

// ssMiscLockAcquire is _subagent_cache_scan_acquire_lock / _recs_lock_acquire:
// the owner token, or ok=false when the lock is held or unusable.
func ssMiscLockAcquire(lock string, stale, now float64) (string, bool) {
	token := ssMiscRandHex(16)
	if os.MkdirAll(filepath.Dir(lock), 0o777) != nil {
		return "", false
	}
	for range 2 {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if os.IsExist(err) {
				if !ssMiscReclaimStale(lock, stale, now) {
					return "", false
				}
				continue
			}
			return "", false
		}
		_, werr := f.WriteString(token)
		_ = f.Close()
		if werr != nil {
			return "", false
		}
		return token, true
	}
	return "", false
}

// ssMiscLockRelease deletes the lock only while it still holds token. A
// non-ASCII lock file raises UnicodeDecodeError out of the helper.
func ssMiscLockRelease(lock, token string) {
	if token == "" {
		return
	}
	data, err := os.ReadFile(lock)
	if err != nil {
		return
	}
	if !ptASCII(string(data)) {
		ssMiscAbortNow()
	}
	if pyStrip(strings.ReplaceAll(string(data), "\r\n", "\n")) == token {
		_ = os.Remove(lock)
	}
}

// ---- win_welcome / v5_welcome / autoupdate_nudge -----------------------------------------

// ssEHWinWelcome is the v5.2.0 Windows notice (stderr), shown once.
func ssEHWinWelcome(c *ssCtx) {
	if ptQTruthy(c.readConfigFlag("v52_windows_welcome_shown", false)) {
		return
	}
	selfcheck := ssDmnMeasurePy(c)
	c.Warn("  [Token Optimizer v5.2.0] Windows support is now live.\n" +
		"  v5.1.0 hooks ran via POSIX shell and failed silently on Windows;\n" +
		"  v5.2.0 uses a cross-platform wrapper so everything now works.\n" +
		"  Verify with: python3 \"" + selfcheck + "\" health-selfcheck\n")
	c.writeConfigFlag("v52_windows_welcome_shown", true)
}

// ssEHV5Welcome is the v5 first-run welcome (redirected to stderr), shown once.
func ssEHV5Welcome(c *ssCtx) {
	if c.lean || ptQTruthy(c.readConfigFlag("v5_welcome_shown", false)) {
		return
	}
	c.Warn(ssV5WelcomeText(c))
	c.writeConfigFlag("v5_welcome_shown", true)
}

// ssEHAutoupdateNudge is the first-run auto-update tip for marketplace installs.
func ssEHAutoupdateNudge(c *ssCtx) {
	alreadyShown := c.readConfigFlag("autoupdate_nudge_shown", false)
	qbDisabled := c.readConfigFlag("quality_bar_disabled", false)
	if !c.lean && ssIsRunningFromPluginCache(c) && !ptQTruthy(alreadyShown) && !ptQTruthy(qbDisabled) {
		c.Print(pyDumps(pyObj{{"systemMessage",
			"  [Token Optimizer] First-run tip: enable auto-update for this marketplace\n" +
				"  so you get bug fixes automatically. In Claude Code:\n\n" +
				"      /plugin  ->  Marketplaces  ->  alexgreensh-token-optimizer\n" +
				"               ->  Enable auto-update"}}, true, false))
		c.writeConfigFlag("autoupdate_nudge_shown", true)
	}
}

// ---- data_migration / tmp_cleanup / prune ------------------------------------------------

// ssEHDataMigration is the one-time copy of the legacy data into the plugin
// data dir, marked by <plugin data>/.migrated.
func ssEHDataMigration(c *ssCtx) {
	target, ok := ptPluginDataDir()
	if !ok {
		ptQFail("plugin data dir this port cannot resolve")
	}
	if target == "" {
		return
	}
	marker := filepath.Join(target, ".migrated")
	if ssMiscExists(marker) {
		return
	}
	cfgDir := filepath.Dir(c.env.configPath())
	if os.MkdirAll(c.snap, 0o777) != nil || os.MkdirAll(cfgDir, 0o777) != nil {
		return
	}
	pairs := [][2]string{
		{filepath.Join(c.home, "_backups", "token-optimizer"), c.snap},
		{filepath.Join(c.home, "token-optimizer"), cfgDir},
	}
	for _, p := range pairs {
		if !isDirFollow(p[0]) {
			continue
		}
		entries, err := ptReadDirUnsorted(p[0])
		if err != nil {
			return // iterdir's OSError leaves the outer try: no marker
		}
		for _, e := range entries {
			src := filepath.Join(p[0], e.Name())
			dst := filepath.Join(p[1], e.Name())
			if isFileFollow(src) && !ssMiscExists(dst) {
				ssMiscCopy2(src, dst)
			}
		}
	}
	_ = ssMiscTouch(marker)
}

// ssMiscCopy2 is shutil.copy2 (content, then mode and times); errors ignored.
func ssMiscCopy2(src, dst string) {
	in, err := os.Open(src)
	if err != nil {
		return
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o666)
	if err != nil {
		return
	}
	_, cerr := io.Copy(out, in)
	if err := out.Close(); cerr != nil || err != nil {
		return
	}
	st, err := os.Stat(src)
	if err != nil {
		return
	}
	atime := st.ModTime()
	if d, ok := st.Sys().(*syscall.Win32FileAttributeData); ok {
		atime = time.Unix(0, d.LastAccessTime.Nanoseconds())
	}
	_ = os.Chtimes(dst, atime, st.ModTime())
	_ = os.Chmod(dst, st.Mode().Perm())
}

// ssEHTmpCleanup removes orphaned settings / checkpoint temp files (> 1 h).
func ssEHTmpCleanup(c *ssCtx) {
	for _, dir := range [][3]string{
		{c.home, ".settings-", ".json"},
		{filepath.Join(c.env.cacheDir, "checkpoints"), ".checkpoint-", ".md"},
	} {
		for _, f := range ssMiscGlob(dir[0], dir[1], dir[2]) {
			st, err := os.Stat(f)
			if err != nil {
				continue
			}
			if ssMiscNowS()-ssMiscMtime(st) > 3600 {
				ssMiscRemoveFile(f)
			}
		}
	}
}

// ssEHPrune keeps the 10 newest quality caches and drops older ones past 7
// days, and drops read-cache decision logs past 7 days.
func ssEHPrune(c *ssCtx) {
	cutoff := ssMiscNowS() - 7*86400
	func() {
		files := ssMiscGlob(c.env.cacheDir, "quality-cache-", ".json")
		mt := make([]float64, len(files))
		for i, f := range files {
			st, err := os.Stat(f)
			if err != nil {
				return // the sort key's OSError: nothing is pruned
			}
			mt[i] = ssMiscMtime(st)
		}
		idx := make([]int, len(files))
		for i := range idx {
			idx[i] = i
		}
		ssMiscStableSortDesc(idx, mt)
		for _, i := range idx[min(10, len(idx)):] {
			if st, err := os.Stat(files[i]); err == nil && ssMiscMtime(st) < cutoff {
				ssMiscRemoveFile(files[i])
			}
		}
	}()
	decisions := filepath.Join(c.snap, "read-cache", "decisions")
	if isDirFollow(decisions) {
		for _, f := range ssMiscGlob(decisions, "", ".jsonl") {
			if st, err := os.Stat(f); err == nil && ssMiscMtime(st) < cutoff {
				ssMiscRemoveFile(f)
			}
		}
	}
}

// ssMiscStableSortDesc is sorted(..., key=mtime, reverse=True) (stable).
func ssMiscStableSortDesc(idx []int, key []float64) {
	for i := 1; i < len(idx); i++ {
		for j := i; j > 0 && key[idx[j]] > key[idx[j-1]]; j-- {
			idx[j], idx[j-1] = idx[j-1], idx[j]
		}
	}
}

// ---- update_check ------------------------------------------------------------------------

// ssEHUpdateCheck is the daily `bash install.sh` spawn of a script install.
func ssEHUpdateCheck(c *ssCtx) {
	installDir := filepath.Join(c.home, "token-optimizer")
	marker := filepath.Join(installDir, ".last-update-check")
	installer := filepath.Join(installDir, "install.sh")
	if c.lean || !isDirFollow(filepath.Join(installDir, ".git")) || !ssMiscExists(installer) {
		return
	}
	if st, err := os.Stat(marker); err == nil && ssMiscNowS()-ssMiscMtime(st) <= 86400 {
		return
	}
	log, err := os.OpenFile(filepath.Join(installDir, ".last-update.log"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return
	}
	spawned := false
	if bash, found := ssMiscSearchExe(c, "bash"); found {
		argv := []string{bash, installer}
		flags := uint32(ptQDetachedProcess | ptQNewProcessGroup | ptQBreakawayFromJob | ptQCreateNoWindow)
		if _, err := ssMiscSpawnFlags(argv, ssMiscBaseEnv(c), installDir, flags, log); err == nil {
			spawned = true
		} else if _, err := ssMiscSpawnFlags(argv, ssMiscBaseEnv(c), installDir, flags&^ptQBreakawayFromJob, log); err == nil {
			spawned = true
		}
	}
	_ = log.Close()
	if !spawned {
		stLogSpawnFailure(c.snap, "update installer spawn failed")
	}
	_ = ssMiscTouch(marker)
}

// ---- vscode ------------------------------------------------------------------------------

// ssEHVSCode is _ensure_vscode_extension(): a no-op unless the hook runs in
// a VS Code-family terminal with an editor CLI on PATH and the 24 h throttle
// is due. The due check itself (`<cli> --list-extensions`, maybe
// `--install-extension`, up to 135 s of child processes) goes to Python.
func ssEHVSCode(c *ssCtx) {
	if ptQTruthy(c.readConfigFlag("vscode_ext_disabled", false)) {
		return
	}
	if !ssVSCodeCLIPresent(c) {
		return
	}
	last := c.readConfigFlag("vscode_ext_last_check", int64(0))
	if f, ok := ptQFloatOrZero(last); ok && ssMiscNowS()-f < 86400 {
		return
	}
	ptQFail("vscode_ext_check_due")
}

// ssVSCodeCLIPresent is `_detect_vscode_family_cli()[1] is not None`.
func ssVSCodeCLIPresent(c *ssCtx) bool {
	term, _ := c.env.env("TERM_PROGRAM")
	inVSCode := term == "vscode"
	if !inVSCode {
		for _, kv := range ssMiscBaseEnv(c) {
			k, _, _ := strings.Cut(kv, "=")
			if strings.HasPrefix(strings.ToUpper(k), "VSCODE_") {
				inVSCode = true
				break
			}
		}
	}
	if !inVSCode {
		return false
	}
	lower := func(k string) string {
		v, _ := c.env.env(k)
		// Only ASCII substrings are tested afterwards; U+0130 and U+212A are
		// the two characters whose lower case is (or starts with) ASCII.
		if strings.ContainsAny(v, "İK") {
			ptQFail("str.lower() of an editor marker that lowers into ASCII")
		}
		return strings.ToLower(v)
	}
	bundle := lower("__CFBundleIdentifier")
	ipc := lower("VSCODE_IPC_HOOK") + lower("VSCODE_GIT_ASKPASS_MAIN")
	var preferred []string
	switch {
	case strings.Contains(bundle, "cursor") || strings.Contains(ipc, "cursor"):
		preferred = []string{"cursor"}
	case strings.Contains(bundle, "windsurf") || strings.Contains(bundle, "exafunction") || strings.Contains(ipc, "windsurf"):
		preferred = []string{"windsurf"}
	case strings.Contains(bundle, "vscodium") || strings.Contains(ipc, "codium"):
		preferred = []string{"codium"}
	}
	for _, name := range append(preferred, "code", "code-insiders", "cursor", "windsurf", "codium") {
		if ssMiscWhich(c, name) {
			return true
		}
	}
	return false
}

// ---- baseline ----------------------------------------------------------------------------

// ssStructuralIntervalS is structural_ledger.SNAPSHOT_INTERVAL_S.
const ssStructuralIntervalS = 6 * 3600

// ssEHBaseline is `_auto_capture_pristine_baseline()`: the structural-ledger
// tick (throttled to 6 h), then the one-time snapshot_before.json. The tick
// and the capture both measure the whole setup (measure_components): when
// either is due, the hook goes to Python.
func ssEHBaseline(c *ssCtx) {
	if ssStructuralTickDue(c) {
		ptQFail("structural_ledger_tick_due")
	}
	if ssMiscExists(filepath.Join(c.snap, "snapshot_before.json")) {
		return
	}
	ptQFail("pristine_baseline_capture")
}

// ssStructuralTickDue is structural_ledger.session_start_tick's throttle:
// true when it would call tick() (and so measure_components()).
func ssStructuralTickDue(c *ssCtx) bool {
	last, has, ok := ssStructuralLastEpoch(filepath.Join(c.snap, "prefix_history.jsonl"))
	if !ok {
		return false // an exception inside session_start_tick: None, no tick
	}
	haveBase := ssMiscExists(filepath.Join(c.snap, "structural_baseline.json"))
	if haveBase && has && ssMiscNowS()-last < ssStructuralIntervalS {
		return false
	}
	return true
}

// ssStructuralLastEpoch is last_history_epoch(dir): (epoch, not None, ok);
// ok=false where session_start_tick's except swallows an error.
func ssStructuralLastEpoch(path string) (float64, bool, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false, true // _read_jsonl's OSError: no rows
	}
	if !utf8.Valid(data) {
		return 0, false, false // UnicodeDecodeError escapes _read_jsonl
	}
	var last any
	have := false
	for _, line := range pySplitlinesUniversal(string(data)) {
		line = pyStrip(line)
		if line == "" {
			continue
		}
		v, err := pyJSONLoads(line)
		if err == errPyJSONUnsure {
			ptQFail("structural history line this port cannot judge")
		}
		if err != nil {
			continue
		}
		last, have = v, true
	}
	if !have {
		return 0, false, true
	}
	row, isObj := last.(pyObj)
	if !isObj {
		return 0, false, false // rows[-1].get: AttributeError
	}
	ts, _ := pyObjGet(row, "ts")
	return ssStructuralToEpoch(ts)
}

var ssISORe = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})[T ](\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,6}))?(?:([+-])(\d{2}):(\d{2}))?$`)

// ssStructuralToEpoch is structural_ledger.to_epoch(ts): (epoch, not None, ok).
func ssStructuralToEpoch(ts any) (float64, bool, bool) {
	switch x := ts.(type) {
	case nil:
		return 0, false, true
	case []any, pyObj:
		return 0, false, true // str(container) is no ISO date: ValueError -> None
	case string:
		s := strings.ReplaceAll(x, "Z", "+00:00")
		m := ssISORe.FindStringSubmatch(s)
		if m == nil {
			ptQFail("structural history ts this port does not parse")
		}
		atoi := func(t string) int {
			n := 0
			for _, ch := range t {
				n = n*10 + int(ch-'0')
			}
			return n
		}
		us := 0
		if m[7] != "" {
			frac := m[7] + strings.Repeat("0", 6-len(m[7]))
			us = atoi(frac)
		}
		loc := time.UTC
		if m[8] != "" {
			if atoi(m[10]) > 59 {
				ptQFail("structural history ts with an offset minute past 59")
			}
			if atoi(m[9]) > 23 {
				return 0, false, true // offset not strictly inside a day: ValueError -> None
			}
			off := atoi(m[9])*3600 + atoi(m[10])*60
			if m[8] == "-" {
				off = -off
			}
			loc = time.FixedZone("", off)
		}
		mo, d, h, mi, sec := atoi(m[2]), atoi(m[3]), atoi(m[4]), atoi(m[5]), atoi(m[6])
		if atoi(m[1]) < 1 || mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 || sec > 59 {
			return 0, false, true // ValueError -> None
		}
		t := time.Date(atoi(m[1]), time.Month(mo), d, h, mi, sec, us*1000, loc)
		if t.Day() != d {
			return 0, false, true // day out of range for month
		}
		return float64(t.UnixMicro()) / 1e6, true, true
	}
	f, st := pyFloatAny(ts) // int / float / bool
	if st != pyFloatOK {
		ptQFail("structural history ts of an unexpected type")
	}
	return f, true, true
}

// pySplitlinesUniversal is iterating a text-mode file: lines split at \n,
// \r and \r\n (the terminators are dropped; strip() would drop them anyway).
func pySplitlinesUniversal(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}
