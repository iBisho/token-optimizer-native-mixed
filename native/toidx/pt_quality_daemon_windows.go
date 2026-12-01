//go:build windows

package main

// pt_quality_daemon_windows.go: measure._daemon_midsession_pulse() (daemon.py
// 6082-6205), the dashboard-daemon liveness pulse quality_cache_gate runs
// first on a due quality tick (slice B4b, posttool-spec.md section 13), with
// runtime._daemon_snapshot_sandboxed / _compute_home_redirected /
// _real_account_home (runtime.py 118-225), _daemon_install_failed_marker_state
// (daemon.py 4028), lifecycle._write_config_flag (3471, under _config_lock),
// _verify_daemon_port (daemon.py 3594, retries=1, timeout 1 s, no sleep),
// _daemon_service_installed (5809: schtasks /Query) and the detached
// `pythonw measure.py daemon-revive` spawn (spawn_utils.spawn_detached).
//
// planDaemonPulse is read-only and settles every early return (sandbox,
// tombstone, opt-out, install-failed marker, the 60 s probe throttle).
// runDaemonPulse does the rest: stamp the probe time, probe the port, check
// the scheduled task, stamp the revive time and spawn the reviver.

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const (
	ptQDaemonPort        = 24842
	ptQDaemonMagic       = "token-optimizer-dashboard-v1"
	ptQDaemonTaskName    = "TokenOptimizerDashboard"
	ptQCreateNoWindow    = 0x08000000
	ptQDetachedProcess   = 0x00000008
	ptQNewProcessGroup   = 0x00000200
	ptQBreakawayFromJob  = 0x01000000
	ptQConfigLockTimeout = 0.075
)

// ptQPulse is a due probe (nil from planDaemonPulse: the pulse returns
// early and touches nothing).
type ptQPulse struct {
	snap          string
	interp        string // sys.executable of the Python hook process
	measurePy     string
	reviveSeconds int64
}

// homeRedirected is runtime._compute_home_redirected().
func (e *ptQEnv) homeRedirected() bool {
	if pyStrip(e.envOr("TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER")) == "1" {
		return false
	}
	real, err := windows.KnownFolderPath(windows.FOLDERID_Profile, 0)
	if err != nil || real == "" {
		return false
	}
	home := pyHome()
	if home == "" {
		ptQFail("Path.home() without USERPROFILE")
	}
	norm := func(p string) string {
		if a, err := filepath.Abs(p); err == nil {
			p = a
		}
		return strings.ToLower(filepath.Clean(p))
	}
	if norm(home) == norm(real) {
		return false
	}
	if a, err1 := filepath.EvalSymlinks(home); err1 == nil {
		if b, err2 := filepath.EvalSymlinks(real); err2 == nil && strings.EqualFold(a, b) {
			return false
		}
	}
	sa, err1 := os.Stat(home)
	sb, err2 := os.Stat(real)
	if err1 == nil && err2 == nil && os.SameFile(sa, sb) {
		return false
	}
	return true
}

// planDaemonPulse: nil when _daemon_midsession_pulse returns before any
// write (noop-sandbox / -tombstoned / -disabled / -install-failed /
// pulse-throttled).
func (e *ptQEnv) planDaemonPulse(interp, pluginRoot string) *ptQPulse {
	if pyStrip(e.envOr("TOKEN_OPTIMIZER_SNAPSHOT_DIR")) != "" || e.homeRedirected() {
		return nil // noop-sandbox (frozen at measure import)
	}
	snap, ok := ptSnapshotDir()
	if !ok {
		ptQFail("snapshot dir this port cannot resolve")
	}
	if _, err := os.Stat(filepath.Join(snap, ".daemon-thrash")); err == nil {
		return nil // noop-tombstoned
	}
	if ptQTruthy(e.readConfigFlag("daemon_disabled", false)) {
		return nil
	}
	if _, err := os.Stat(filepath.Join(snap, ".daemon-install-failed")); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return nil // "unknown" counts as present
	}
	probe := e.intEnv("TOKEN_OPTIMIZER_DAEMON_PULSE_PROBE", 60)
	if last, ok := ptQFloatOrZero(e.readConfigFlag("last_daemon_midsession_probe", int64(0))); ok {
		if float64(e.now.UnixNano())/1e9-last < float64(probe) {
			return nil // pulse-throttled
		}
	}
	if interp == "" {
		ptQFail("unknown interpreter for the daemon-revive spawn")
	}
	measurePy, err := filepath.EvalSymlinks(filepath.Join(pluginRoot, "skills", "token-optimizer", "scripts", "measure.py"))
	if err != nil {
		ptQFail("measure.py path")
	}
	if a, err := filepath.Abs(measurePy); err == nil {
		measurePy = a
	}
	return &ptQPulse{snap: snap, interp: interp, measurePy: measurePy,
		reviveSeconds: e.intEnv("TOKEN_OPTIMIZER_DAEMON_PULSE_REVIVE", 300)}
}

// writeConfigFlag is _write_config_flag(key, value) (int values here).
func (e *ptQEnv) writeConfigFlag(key string, value int64, remaining func() float64) {
	cfgPath := e.configPath()
	dir := filepath.Dir(cfgPath)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return
	}
	l := newPtLease(filepath.Join(dir, ".config.lease"), ptQConfigLockTimeout, true)
	l.deadline = ptLeaseDeadline(remaining)
	if !l.acquire() {
		return
	}
	defer l.release()
	cfg := pyObj{}
	f := ptQReadJSON(cfgPath, false)
	if f.state == ptQFileOK {
		if o, ok := f.v.(pyObj); ok {
			cfg = o
		}
	} else if f.state == ptQFileBadUTF8 {
		return // UnicodeDecodeError is not caught there: the write is abandoned
	}
	cfg = pyObjSet(cfg, key, value)
	tmp, err := os.CreateTemp(dir, ".config-*.json")
	if err != nil {
		return
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(strings.ReplaceAll(pyDumpsIndent(cfg, true), "\n", "\r\n") + "\r\n")
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		_ = os.Remove(name)
		return
	}
	if err := os.Rename(name, cfgPath); err != nil {
		_ = os.Remove(name)
	}
}

// ptQVerifyDaemonPort is _verify_daemon_port(timeout_seconds=1, retries=1,
// retry_sleep=0).
func ptQVerifyDaemonPort() bool {
	addr := "127.0.0.1:" + strconv.Itoa(ptQDaemonPort)
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	client := &http.Client{Timeout: time.Second}
	req, err := http.NewRequest("GET", "http://"+addr+"/__to_ping", nil)
	if err != nil {
		return false
	}
	req.Host = addr
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false // urllib raises HTTPError (a URLError): the attempt fails
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return false
	}
	return pyStrip(strings.ToValidUTF8(string(body), "�")) == ptQDaemonMagic
}

// ptQServiceInstalled is _daemon_service_installed("Windows").
func ptQServiceInstalled() bool {
	cmd := exec.Command("schtasks", "/Query", "/TN", ptQDaemonTaskName)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: ptQCreateNoWindow}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return false
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		return false
	}
}

// ptQDetachedPython is _detached_python_exe(): pythonw.exe beside the
// interpreter unless either is an MS Store alias.
func ptQDetachedPython(interp string) string {
	isAlias := func(p string) bool {
		return strings.Contains(strings.ToLower(strings.ReplaceAll(p, "/", `\`)), `\windowsapps\`)
	}
	if !isAlias(interp) {
		cand := filepath.Join(filepath.Dir(interp), "pythonw.exe")
		if _, err := os.Stat(cand); err == nil && !isAlias(cand) {
			return cand
		}
	}
	return interp
}

// runDaemonPulse is the probe-due part of the pulse.
func (e *ptQEnv) runDaemonPulse(p *ptQPulse, remaining func() float64) {
	now := time.Now()
	e.writeConfigFlag("last_daemon_midsession_probe", now.Unix(), remaining)
	if ptQVerifyDaemonPort() {
		return
	}
	if ptQServiceInstalled() {
		if last, ok := ptQFloatOrZero(e.readConfigFlag("last_daemon_midsession_revive", int64(0))); ok &&
			float64(now.UnixNano())/1e9-last < float64(p.reviveSeconds) {
			return // revive-throttled
		}
	}
	e.writeConfigFlag("last_daemon_midsession_revive", now.Unix(), remaining)
	argv := []string{ptQDetachedPython(p.interp), p.measurePy, "daemon-revive"}
	flags := uint32(ptQDetachedProcess | ptQNewProcessGroup | ptQBreakawayFromJob | ptQCreateNoWindow)
	spawn := func(fl uint32) error {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: fl}
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	if err := spawn(flags); err != nil {
		if err2 := spawn(flags &^ ptQBreakawayFromJob); err2 != nil {
			logDir := filepath.Join(p.snap, "logs")
			if os.MkdirAll(logDir, 0o777) == nil {
				if f, err := os.OpenFile(filepath.Join(logDir, "spawn-failures.log"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666); err == nil {
					_, _ = f.WriteString(time.Now().Format("2006-01-02T15:04:05") + " daemon-revive spawn failed\r\n")
					_ = f.Close()
				}
			}
		}
	}
}
