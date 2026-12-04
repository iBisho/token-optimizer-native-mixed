//go:build windows

package main

// ss_daemon_windows.go: the dashboard-daemon helpers the SessionStart
// ensure-health daemon blocks (ss_eh_daemon_windows.go) read, ported from
// skills/token-optimizer/scripts/_measure/:
//
//	runtime.py   _daemon_snapshot_sandboxed, _remote_lean_profile
//	daemon.py    _read_plugin_version (TOKEN_OPTIMIZER_VERSION),
//	             _daemon_install_failed_marker_state / _present / _reason,
//	             _clear_daemon_install_failed_marker, _daemon_resurrection_blocked,
//	             _windows_gui_python, _generate_windows_launcher_cmd,
//	             _heal_one_launcher_shim, _windows_task_action_info,
//	             _windows_action_is_console_flasher, _windows_action_is_dead_path,
//	             _daemon_ensure_throttle_seconds
//	dashboard.py _measure_cli
//
// The seams below are the only places a block touches the OS scheduler, the
// daemon port or a child process; unit tests replace them.

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/windows"
)

const (
	ssDmnScriptName       = "dashboard-server.py"
	ssDmnLauncherName     = "dashboard-launcher.cmd" // WINDOWS_LAUNCHER_NAME
	ssDmnInstallFailed    = ".daemon-install-failed" // DAEMON_INSTALL_FAILED_BREADCRUMB
	ssDmnThrash           = ".daemon-thrash"         // DAEMON_THRASH_BREADCRUMB
	ssDmnDefaultVersion   = "0.0.0"                  // _read_plugin_version's default as measure.py binds it
	ssDmnEnsureThrottle   = 24 * 3600                // _daemon_ensure_throttle_seconds default
	ssDmnTaskQueryTimeout = 10 * time.Second         // _windows_task_action_info's timeout
)

// Seams: tests replace them.
var (
	// ssDmnSandboxed is _daemon_snapshot_sandboxed(): the snapshot override
	// or a redirected home (both frozen at measure import).
	ssDmnSandboxed = func(c *ssCtx) bool {
		return pyStrip(c.env.envOr("TOKEN_OPTIMIZER_SNAPSHOT_DIR")) != "" || c.env.homeRedirected()
	}
	ssDmnServiceInstalled = ptQServiceInstalled // _daemon_service_installed("Windows")
	ssDmnVerifyPort       = ptQVerifyDaemonPort // _verify_daemon_port(timeout_seconds=1, retries=1, retry_sleep=0)
	ssDmnSpawn            = stSpawnDetached     // spawn_utils.spawn_detached
	ssDmnTaskXML          = ssDmnQueryTaskXML   // schtasks /Query /TN TokenOptimizerDashboard /XML ONE
	ssDmnNow              = time.Now            // time.time()
)

// ssDmnRemoteLean is runtime._remote_lean_profile(). The native run only
// starts on a local host (ssRun hands a cloud / Cowork VM to Python), where
// is_claude_code_cloud() is False, so the answer is always False here.
func ssDmnRemoteLean(c *ssCtx) bool {
	switch strings.ToLower(pyStrip(c.env.envOr("TOKEN_OPTIMIZER_REMOTE_LEAN"))) {
	case "0", "false", "no", "off":
		return false
	}
	if !ptLocalHost() {
		ptQFail("remote host for the lean profile")
	}
	return false
}

// ssDmnNowS is time.time().
func ssDmnNowS() float64 { return float64(ssDmnNow().UnixNano()) / 1e9 }

// ssDmnThrottleS is _daemon_ensure_throttle_seconds().
func ssDmnThrottleS(c *ssCtx) float64 {
	return float64(c.env.intEnv("TOKEN_OPTIMIZER_DAEMON_ENSURE_THROTTLE", ssDmnEnsureThrottle))
}

// ssDmnMeasurePy is str(MEASURE_PY_PATH) (Path(measure.__file__).resolve()).
func ssDmnMeasurePy(c *ssCtx) string {
	p, ok := ptResolveExisting(filepath.Join(c.plan.root, "skills", "token-optimizer", "scripts", "measure.py"))
	if !ok {
		ptQFail("measure.py path")
	}
	return p
}

// ssDmnMeasureCLI is _measure_cli() on Windows: `python "<measure.py>"`.
func ssDmnMeasureCLI(c *ssCtx) string {
	return "python " + ptShellPath(ssDmnMeasurePy(c))
}

// ssDmnVersion is TOKEN_OPTIMIZER_VERSION (_read_plugin_version("0.0.0")):
// <plugin root>/.claude-plugin/plugin.json "version", stripped, when the
// resolved measure.py sits at <root>/skills/token-optimizer/scripts/measure.py.
func ssDmnVersion(c *ssCtx) string {
	here := ssDmnMeasurePy(c)
	dir := here
	for _, want := range []string{"measure.py", "scripts", "token-optimizer", "skills"} {
		if filepath.Base(dir) != want {
			return ssDmnDefaultVersion
		}
		dir = filepath.Dir(dir)
	}
	f := ptQReadJSON(filepath.Join(dir, ".claude-plugin", "plugin.json"), false)
	if f.state != ptQFileOK {
		return ssDmnDefaultVersion // not a file / OSError / ValueError
	}
	obj, ok := f.v.(pyObj)
	if !ok {
		ptQFail("plugin.json is not an object") // .get raises AttributeError at measure import
	}
	if v, has := pyObjGet(obj, "version"); has {
		if s, isStr := v.(string); isStr && pyStrip(s) != "" {
			return pyStrip(s)
		}
	}
	return ssDmnDefaultVersion
}

// ---- the sticky install-failed marker ---------------------------------------------------

func ssDmnMarkerPath(c *ssCtx) string { return filepath.Join(c.snap, ssDmnInstallFailed) }

// ssDmnMarkerPresent is _daemon_install_failed_marker_present(): only a
// definitive "not found" reads as absent ('unknown' counts as present).
func ssDmnMarkerPresent(c *ssCtx) bool {
	_, err := os.Stat(ssDmnMarkerPath(c))
	return err == nil || !os.IsNotExist(err)
}

// ssDmnInstallFailedReason is _daemon_install_failed_reason(): the first
// line of the marker, ok=false for None.
func ssDmnInstallFailedReason(c *ssCtx) (string, bool) {
	data, err := os.ReadFile(ssDmnMarkerPath(c))
	if err != nil {
		return "", false
	}
	if !utf8.Valid(data) {
		ptQFail("install-failed marker that is not UTF-8") // errors="replace" not reproduced
	}
	text := pyStrip(ssDmnUniversalNewlines(string(data)))
	lines := pySplitlines(text)
	if len(lines) == 0 {
		return "", false
	}
	return lines[0], true
}

// ssDmnClearMarker is _clear_daemon_install_failed_marker(): unlink (never a
// directory, never clearing a read-only attribute, like os.unlink), then a
// read-back; a marker that stayed earns the stderr warning.
func ssDmnClearMarker(c *ssCtx) {
	p := ssDmnMarkerPath(c)
	name, err := windows.UTF16PtrFromString(p)
	if err == nil {
		err = windows.DeleteFile(name)
	}
	if err != nil && os.IsNotExist(err) {
		return
	}
	if !ssDmnMarkerPresent(c) {
		return
	}
	c.Warn("[Token Optimizer] Warning: could not remove " + p + " -- daemon self-heal stays " +
		"DISABLED until this file is removed (delete it manually, then " +
		"re-run: " + ssDmnMeasureCLI(c) + " setup-daemon).\n")
}

// ssDmnResurrectionBlocked is _daemon_resurrection_blocked() is not None.
func ssDmnResurrectionBlocked(c *ssCtx) bool {
	if ssDmnSandboxed(c) {
		return true
	}
	if _, err := os.Stat(filepath.Join(c.snap, ssDmnThrash)); err == nil {
		return true // tombstoned
	}
	if ptQTruthy(c.readConfigFlag("daemon_disabled", false)) {
		return true
	}
	return ssDmnMarkerPresent(c)
}

// ssDmnThrottled is `time.time() - float(flag or 0) < throttle`, False where
// float() raises (the callers' except (TypeError, ValueError): pass).
func ssDmnThrottled(c *ssCtx, key string) bool {
	last, ok := ptQFloatOrZero(c.readConfigFlag(key, int64(0)))
	return ok && ssDmnNowS()-last < ssDmnThrottleS(c)
}

// ---- interpreter -------------------------------------------------------------------------

func ssDmnIsStoreAlias(p string) bool {
	return strings.Contains(strings.ToLower(strings.ReplaceAll(p, "/", `\`)), `\windowsapps\`)
}

// ssDmnHasGUIPython is _windows_gui_python() is not None for sys.executable.
func ssDmnHasGUIPython(interp string) bool {
	if interp == "" || ssDmnIsStoreAlias(interp) {
		return false // Path("").with_name raises: the helper degrades to None
	}
	cand := filepath.Join(filepath.Dir(interp), "pythonw.exe")
	if _, err := os.Stat(cand); err != nil {
		return false
	}
	return !ssDmnIsStoreAlias(cand)
}

// ---- the .cmd launcher shim ---------------------------------------------------------------

// ssDmnLauncherCmd is _generate_windows_launcher_cmd(script, log_dir).
func ssDmnLauncherCmd(script, logDir string) string {
	rung := func(inv string) string {
		return inv + ` "%DAEMON_SCRIPT%" 1>>"%STDOUT_LOG%" 2>>"%STDERR_LOG%"` + "\r\n" +
			`if not "%ERRORLEVEL%"=="9009" exit /b %ERRORLEVEL%` + "\r\n"
	}
	script = strings.ReplaceAll(script, "%", "%%")
	logDir = strings.ReplaceAll(logDir, "%", "%%")
	return "@echo off\r\n" +
		"chcp 65001\r\n" +
		"REM Token Optimizer dashboard daemon launcher (v5.3.2+).\r\n" +
		"REM Auto-generated. Resolves Python at runtime so interpreter upgrades\r\n" +
		"REM do not break the scheduled task.\r\n" +
		"REM GUI-subsystem interpreters first (pythonw/pyw) so the daemon\r\n" +
		"REM itself never owns a console. 9009 = cmd's 'command not found'.\r\n" +
		"REM The pythonw.exe rung skips Microsoft Store aliases (WindowsApps):\r\n" +
		"REM they exit 0 silently under Task Scheduler and would end the ladder\r\n" +
		"REM with no daemon started.\r\n" +
		"setlocal\r\n" +
		`set "DAEMON_SCRIPT=` + script + `"` + "\r\n" +
		`set "STDOUT_LOG=` + logDir + `\stdout.log"` + "\r\n" +
		`set "STDERR_LOG=` + logDir + `\stderr.log"` + "\r\n" +
		`if not exist "%DAEMON_SCRIPT%" (` + "\r\n" +
		`  echo [%DATE% %TIME%] daemon script missing: "%DAEMON_SCRIPT%" >> "%STDERR_LOG%"` + "\r\n" +
		"  exit /b 1\r\n" +
		")\r\n" +
		`set "PYW_EXE="` + "\r\n" +
		`for %%I in (pythonw.exe) do set "PYW_EXE=%%~$PATH:I"` + "\r\n" +
		`if defined PYW_EXE if /i not "%PYW_EXE:windowsapps=%"=="%PYW_EXE%" set "PYW_EXE="` + "\r\n" +
		`if defined PYW_EXE "%PYW_EXE%" "%DAEMON_SCRIPT%" 1>>"%STDOUT_LOG%" 2>>"%STDERR_LOG%"` + "\r\n" +
		`if defined PYW_EXE if not "%ERRORLEVEL%"=="9009" exit /b %ERRORLEVEL%` + "\r\n" +
		rung("pyw.exe -3") +
		rung("py.exe -3") +
		rung("python.exe") +
		`echo [%DATE% %TIME%] No Python found on PATH -- install python.org or winget install Python.Python.3 >> "%STDERR_LOG%"` + "\r\n" +
		"exit /b 2\r\n"
}

// ssDmnLinkCount is os.lstat(path).st_nlink.
func ssDmnLinkCount(p string) (uint32, error) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return 0, err
	}
	return info.NumberOfLinks, nil
}

// ssDmnHealOneShim is _heal_one_launcher_shim(launcher, daemon_script): an
// EXISTING shim whose bytes differ from today's is replaced atomically, never
// through a symlink or a hard link. Any OSError: no rewrite (the caller's
// `except OSError: continue`).
func ssDmnHealOneShim(launcher, script, logDir string) bool {
	if st, err := os.Stat(launcher); err != nil || !st.Mode().IsRegular() {
		return false
	}
	desired := ssDmnLauncherCmd(script, logDir)
	cur, err := os.ReadFile(launcher)
	if err != nil || string(cur) == desired {
		return false
	}
	lst, err := os.Lstat(launcher)
	if err != nil || lst.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if n, err := ssDmnLinkCount(launcher); err != nil || n > 1 {
		return false
	}
	_ = os.MkdirAll(logDir, 0o777)
	tmp, err := os.CreateTemp(filepath.Dir(launcher), ".dashboard-launcher.*.tmp")
	if err != nil {
		return false
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(desired)
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		_ = os.Remove(name)
		return false
	}
	if err := os.Rename(name, launcher); err != nil {
		_ = os.Remove(name)
		return false
	}
	return true
}

// ---- the registered Scheduled Task -------------------------------------------------------

// ssDmnUniversalNewlines is text-mode reading's newline translation.
func ssDmnUniversalNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// ssDmnQueryTaskXML is the `schtasks /Query /TN TokenOptimizerDashboard /XML
// ONE` run of _windows_task_action_info (capture_output, text, timeout 10 s,
// CREATE_NO_WINDOW), NULs stripped. ok=false: the query failed (OSError,
// timeout, non-zero exit). schtasks writes the console code page to a pipe and
// Python decodes it with the locale encoding: only ASCII output is read here.
func ssDmnQueryTaskXML() (string, bool) {
	cmd := exec.Command("schtasks", "/Query", "/TN", ptQDaemonTaskName, "/XML", "ONE")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: ptQCreateNoWindow}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, io.Discard
	if err := cmd.Start(); err != nil {
		return "", false
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return "", false
		}
	case <-time.After(ssDmnTaskQueryTimeout):
		_ = cmd.Process.Kill()
		<-done
		return "", false
	}
	raw := bytes.ReplaceAll(out.Bytes(), []byte{0}, nil)
	for _, b := range raw {
		if b >= 0x80 {
			ptQFail("non-ASCII schtasks output")
		}
	}
	return ssDmnUniversalNewlines(string(raw)), true
}

// Python's \s for a str pattern, restricted to ASCII (the XML is ASCII here).
const ssDmnPySpace = `[\t\n\x0b\f\r \x1c-\x1f]`

var (
	ssDmnCommandRe  = regexp.MustCompile(`(?is)<Command>(.*?)</Command>`)
	ssDmnSettingsRe = regexp.MustCompile(`(?is)<Settings>(.*?)</Settings>`)
	ssDmnEnabledRe  = regexp.MustCompile(`(?i)<Enabled>` + ssDmnPySpace + `*(true|false)` + ssDmnPySpace + `*</Enabled>`)
	ssDmnDriveRe    = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

// ssDmnTaskAction is _windows_task_action_info()'s (command, enabled):
// has=false for (None, None); enabled is -1 (None), 0 (False) or 1 (True).
func ssDmnTaskAction() (command string, has bool, enabled int) {
	raw, ok := ssDmnTaskXML()
	if !ok {
		return "", false, -1
	}
	m := ssDmnCommandRe.FindStringSubmatch(raw)
	if m == nil {
		return "", false, -1
	}
	command, enabled = pyStrip(m[1]), -1
	if s := ssDmnSettingsRe.FindStringSubmatch(raw); s != nil {
		if en := ssDmnEnabledRe.FindStringSubmatch(s[1]); en != nil {
			enabled = 0
			if strings.ToLower(en[1]) == "true" {
				enabled = 1
			}
		}
	}
	return command, true, enabled
}

// ssDmnXMLUnescape is xml.sax.saxutils.unescape(s, {"&quot;": '"', "&apos;": "'"}).
func ssDmnXMLUnescape(s string) string {
	for _, r := range [][2]string{{"&lt;", "<"}, {"&gt;", ">"}, {"&quot;", `"`}, {"&apos;", "'"}, {"&amp;", "&"}} {
		s = strings.ReplaceAll(s, r[0], r[1])
	}
	return s
}

// ssDmnCleanCommand is unescape(command).strip().strip('"').strip().
func ssDmnCleanCommand(command string) string {
	return pyStrip(strings.Trim(pyStrip(ssDmnXMLUnescape(command)), `"`))
}

// ssDmnIsConsoleFlasher is _windows_action_is_console_flasher(command).
func ssDmnIsConsoleFlasher(command string) bool {
	if command == "" {
		return false
	}
	name := strings.ReplaceAll(ssDmnCleanCommand(command), "/", `\`)
	if i := strings.LastIndex(name, `\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.ToLower(strings.Trim(pyStrip(name), `"`))
	if strings.HasSuffix(name, ".cmd") || strings.HasSuffix(name, ".bat") {
		return name == ssDmnLauncherName
	}
	switch name {
	case "py.exe", "python.exe", "python3.exe": // _WINDOWS_CONSOLE_ACTION_EXES
		return true
	}
	return false
}

// ssDmnIsDeadPath is _windows_action_is_dead_path(command).
func ssDmnIsDeadPath(command string) bool {
	if command == "" {
		return false
	}
	cmd := ssDmnCleanCommand(command)
	if cmd == "" {
		return false
	}
	if !ssDmnDriveRe.MatchString(cmd) && !strings.HasPrefix(cmd, `\\`) {
		return false
	}
	_, err := os.Stat(cmd)
	return err != nil
}
