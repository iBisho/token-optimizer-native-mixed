//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ssDmnFake records what the daemon blocks asked of the OS.
type ssDmnFake struct {
	sandboxed, installed, alive bool
	xml                         string
	xmlOK                       bool
	spawnOK                     bool
	spawned                     [][]string
	queries, probes             int
}

// newSsDmnTestCtx: a ctx over temp dirs (snapshot override for config.json,
// a plugin root with measure.py and plugin.json) and every OS seam faked.
func newSsDmnTestCtx(t *testing.T) (*ssCtx, *ssDmnFake) {
	t.Helper()
	snap := t.TempDir()
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_SNAPSHOT_DIR": snap})
	root := t.TempDir()
	ptQWrite(t, filepath.Join(root, "skills", "token-optimizer", "scripts", "measure.py"), "#")
	ptQWrite(t, filepath.Join(root, ".claude-plugin", "plugin.json"), `{"name": "x", "version": " 9.8.7 "}`)
	c := &ssCtx{in: map[string]any{}, env: e, home: e.claudeDir, snap: snap,
		plan: hookPlan{root: root}, interp: filepath.Join(t.TempDir(), "python.exe")}
	f := &ssDmnFake{spawnOK: true}
	saved := []any{ssDmnSandboxed, ssDmnServiceInstalled, ssDmnVerifyPort, ssDmnSpawn, ssDmnTaskXML, ssDmnNow}
	t.Cleanup(func() {
		ssDmnSandboxed = saved[0].(func(*ssCtx) bool)
		ssDmnServiceInstalled = saved[1].(func() bool)
		ssDmnVerifyPort = saved[2].(func() bool)
		ssDmnSpawn = saved[3].(func([]string, []string, string) bool)
		ssDmnTaskXML = saved[4].(func() (string, bool))
		ssDmnNow = saved[5].(func() time.Time)
	})
	ssDmnSandboxed = func(*ssCtx) bool { return f.sandboxed }
	ssDmnServiceInstalled = func() bool { return f.installed }
	ssDmnVerifyPort = func() bool { f.probes++; return f.alive }
	ssDmnSpawn = func(argv, env []string, cwd string) bool { f.spawned = append(f.spawned, argv); return f.spawnOK }
	ssDmnTaskXML = func() (string, bool) { f.queries++; return f.xml, f.xmlOK }
	ssDmnNow = func() time.Time { return time.Unix(1_800_000_000, 0) }
	return c, f
}

// ssDmnRun runs a block: ok=false when it handed off.
func ssDmnRun(c *ssCtx, fn ssStep) (ok bool) {
	_, ok = ptQTry(func() bool { fn(c); return true })
	return ok
}

func ssDmnConfig(t *testing.T, c *ssCtx, body string) {
	ptQWrite(t, filepath.Join(c.snap, "config", "config.json"), body)
}

func TestSsDmnVersionAndCLI(t *testing.T) {
	c, _ := newSsDmnTestCtx(t)
	if v := ssDmnVersion(c); v != "9.8.7" {
		t.Errorf("version %q", v)
	}
	ptQWrite(t, filepath.Join(c.plan.root, ".claude-plugin", "plugin.json"), "\ufeff{\"version\": \"1\"}")
	if v := ssDmnVersion(c); v != "0.0.0" {
		t.Errorf("BOM manifest: %q", v)
	}
	ptQWrite(t, filepath.Join(c.plan.root, ".claude-plugin", "plugin.json"), `[1]`)
	if ssDmnRun(c, func(c *ssCtx) { ssDmnVersion(c) }) {
		t.Error("a non-object manifest must hand off")
	}
	cli := ssDmnMeasureCLI(c)
	if !strings.HasPrefix(cli, "python ") || !strings.Contains(cli, "/skills/token-optimizer/scripts/measure.py") {
		t.Errorf("cli %q", cli)
	}
}

func TestSsEHDaemonReviveFirst(t *testing.T) {
	c, f := newSsDmnTestCtx(t)
	f.sandboxed = true
	ssEHDaemonReviveFirst(c)
	if len(f.spawned) != 0 {
		t.Fatal("sandboxed: no spawn")
	}
	f.sandboxed = false
	ssEHDaemonReviveFirst(c)
	if len(f.spawned) != 1 || f.spawned[0][2] != "daemon-revive" || !strings.HasSuffix(f.spawned[0][1], "measure.py") ||
		f.spawned[0][0] != c.interp {
		t.Fatalf("spawn %v", f.spawned)
	}
	f.spawnOK = false
	ssEHDaemonReviveFirst(c)
	data, err := os.ReadFile(filepath.Join(c.snap, "logs", "spawn-failures.log"))
	if err != nil || !strings.Contains(string(data), " SessionStart daemon-revive spawn failed\r\n") {
		t.Errorf("spawn failure log: %q %v", data, err)
	}
}

func TestSsEHDaemonUpdate(t *testing.T) {
	c, f := newSsDmnTestCtx(t)
	script := filepath.Join(c.snap, "dashboard-server.py")
	if !ssDmnRun(c, ssEHDaemonUpdate) {
		t.Error("no script: nothing to do")
	}
	ptQWrite(t, script, "x\r\nTOKEN_OPTIMIZER_DAEMON_VERSION = \"9.8.7\"\r\n")
	if !ssDmnRun(c, ssEHDaemonUpdate) {
		t.Error("current script: native")
	}
	legacy := filepath.Join(c.home, "_backups", "token-optimizer", "dashboard-server.py")
	ptQWrite(t, legacy, "TOKEN_OPTIMIZER_DAEMON_VERSION = \"9.8.6\"\n")
	if ssDmnRun(c, ssEHDaemonUpdate) {
		t.Error("stale legacy script: hand off")
	}
	f.sandboxed = true
	if !ssDmnRun(c, ssEHDaemonUpdate) {
		t.Error("sandboxed: candidate set is empty")
	}
	f.sandboxed = false
	c.lean = true
	if !ssDmnRun(c, ssEHDaemonUpdate) {
		t.Error("lean: candidate set is empty")
	}
}

func TestSsEHDaemonEnsure(t *testing.T) {
	c, f := newSsDmnTestCtx(t)
	f.installed, f.alive = true, true
	if !ssDmnRun(c, ssEHDaemonEnsure) || c.out.Len() != 0 {
		t.Fatal("healthy: silent")
	}

	// Install-failed marker + a dead port: the user-visible systemMessage.
	marker := filepath.Join(c.snap, ".daemon-install-failed")
	ptQWrite(t, marker, "2026-01-02T03:04:05Z schtasks-missing caf\u00e9\r\nmore\n")
	f.alive = false
	if !ssDmnRun(c, ssEHDaemonEnsure) {
		t.Fatal("install-failed: native")
	}
	want := `{"systemMessage": "  [Token Optimizer] Dashboard daemon self-heal disabled: install failed permanently ` +
		`(2026-01-02T03:04:05Z schtasks-missing caf\u00e9). Retry: ` +
		strings.ReplaceAll(ssDmnMeasureCLI(c), `"`, `\"`) + ` setup-daemon"}` + "\n"
	if got := c.out.String(); got != want {
		t.Errorf("message:\n%s\nwant\n%s", got, want)
	}
	c.out.Reset()
	ptQWrite(t, marker, "  \n")
	ssEHDaemonEnsure(c)
	if !strings.Contains(c.out.String(), "(reason unknown)") {
		t.Errorf("empty marker: %s", c.out.String())
	}
	c.out.Reset()

	// Marker + a live daemon: the marker is cleared, nothing printed.
	f.alive = true
	ssEHDaemonEnsure(c)
	if _, err := os.Stat(marker); !os.IsNotExist(err) || c.out.Len() != 0 || c.err.Len() != 0 {
		t.Errorf("marker clear: %v %q %q", err, c.out.String(), c.err.String())
	}
	// A marker that cannot be unlinked (a directory) warns on stderr.
	if err := os.MkdirAll(marker, 0o755); err != nil {
		t.Fatal(err)
	}
	ssEHDaemonEnsure(c)
	if !strings.Contains(c.err.String(), "could not remove "+marker+" -- daemon self-heal stays DISABLED") {
		t.Errorf("clear warning: %q", c.err.String())
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	// Dead daemon: throttled -> silent; due -> Python.
	f.installed, f.alive = true, false
	ssDmnConfig(t, c, `{"last_daemon_ensure_attempt": 1799999000}`)
	if !ssDmnRun(c, ssEHDaemonEnsure) {
		t.Error("throttled repair: native")
	}
	ssDmnConfig(t, c, `{"last_daemon_ensure_attempt": "junk"}`)
	if ssDmnRun(c, ssEHDaemonEnsure) {
		t.Error("float() raises -> not throttled -> repair -> hand off")
	}
	ssDmnConfig(t, c, `{"last_daemon_ensure_attempt": 1}`)
	if ssDmnRun(c, ssEHDaemonEnsure) {
		t.Error("due repair: hand off")
	}

	// Opt-out and sandbox: no probe at all.
	f.probes = 0
	ssDmnConfig(t, c, `{"daemon_disabled": true}`)
	if !ssDmnRun(c, ssEHDaemonEnsure) || f.probes != 0 {
		t.Error("opt-out: no probe")
	}
	ssDmnConfig(t, c, `{}`)
	f.sandboxed = true
	if !ssDmnRun(c, ssEHDaemonEnsure) || f.probes != 0 {
		t.Error("sandboxed: no probe")
	}
}

func TestSsEHKeepwarmPlist(t *testing.T) {
	c, f := newSsDmnTestCtx(t)
	f.sandboxed = true
	if !ssDmnRun(c, ssEHKeepwarmPlist) {
		t.Error("sandboxed: False")
	}
}

func TestSsDmnTaskClassify(t *testing.T) {
	for cmd, want := range map[string]bool{
		`&quot;C:\x\Dashboard-Launcher.CMD&quot;`: true,
		`C:/x/other.cmd`:           false,
		`C:\Python312\python.exe`:  true,
		`py.exe`:                   true,
		`C:\Python312\pythonw.exe`: false,
		``:                         false,
	} {
		if got := ssDmnIsConsoleFlasher(cmd); got != want {
			t.Errorf("flasher(%q) = %v", cmd, got)
		}
	}
	dir := t.TempDir()
	live := filepath.Join(dir, "pythonw.exe")
	ptQWrite(t, live, "")
	for cmd, want := range map[string]bool{
		live:                                    false,
		"&quot;" + live + "x&quot;":             true,
		"pythonw.exe":                           false,
		`\\server\share\definitely-missing.exe`: true,
	} {
		if got := ssDmnIsDeadPath(cmd); got != want {
			t.Errorf("dead(%q) = %v", cmd, got)
		}
	}
	if ssDmnXMLUnescape("&amp;lt;&quot;") != `&lt;"` {
		t.Error("unescape order")
	}
}

func ssDmnTaskXMLFor(command, enabled string) string {
	return "<?xml version=\"1.0\" encoding=\"UTF-16\"?>\n<Task>\n  <Triggers><LogonTrigger><Enabled>true</Enabled></LogonTrigger></Triggers>\n" +
		"  <Settings>\n    <Enabled>" + enabled + "</Enabled>\n  </Settings>\n" +
		"  <Actions><Exec><Command>" + command + "</Command></Exec></Actions>\n</Task>\n"
}

func TestSsEHConsoleFlash(t *testing.T) {
	c, f := newSsDmnTestCtx(t)
	launcher := filepath.Join(c.snap, "dashboard-launcher.cmd")
	ptQWrite(t, launcher, "@echo off\r\npy.exe -3 x\r\n")
	live := filepath.Join(t.TempDir(), "pythonw.exe")
	ptQWrite(t, live, "")
	f.xml, f.xmlOK = ssDmnTaskXMLFor(live, "true"), true

	if !ssDmnRun(c, ssEHConsoleFlash) {
		t.Fatal("healthy action: native")
	}
	data, _ := os.ReadFile(launcher)
	if string(data) != ssDmnLauncherCmd(filepath.Join(c.snap, "dashboard-server.py"), filepath.Join(c.snap, "logs")) {
		t.Errorf("shim not rewritten: %q", data)
	}
	if !strings.Contains(c.err.String(), "Healed Windows daemon launcher") || f.queries != 1 {
		t.Errorf("stderr %q queries %d", c.err.String(), f.queries)
	}
	if v := c.readConfigFlag("last_windows_task_action_check", nil); pyDumps(v, true, false) != "1800000000" {
		t.Errorf("stamp %v (%T)", v, v)
	}
	// Second run: the shim matches, the task check is throttled.
	c.err.Reset()
	ssEHConsoleFlash(c)
	if c.err.Len() != 0 || f.queries != 1 {
		t.Errorf("idempotent: %q %d", c.err.String(), f.queries)
	}

	// A console-flasher action with a pythonw twin: the task heal is Python's,
	// handed off before the stamp is written.
	ssDmnConfig(t, c, `{}`)
	ptQWrite(t, filepath.Join(filepath.Dir(c.interp), "pythonw.exe"), "")
	f.xml = ssDmnTaskXMLFor(`&quot;`+launcher+`&quot;`, "true")
	if ssDmnRun(c, ssEHConsoleFlash) {
		t.Error("flasher action: hand off")
	}
	if c.readConfigFlag("last_windows_task_action_check", nil) != nil {
		t.Error("stamp written before the hand-off")
	}
	// ... unless the task is disabled, or the flash heal is throttled.
	f.xml = ssDmnTaskXMLFor(`&quot;`+launcher+`&quot;`, "false")
	if !ssDmnRun(c, ssEHConsoleFlash) {
		t.Error("disabled task: native")
	}
	ssDmnConfig(t, c, `{"last_daemon_flash_heal_attempt": 1799999999}`)
	f.xml = ssDmnTaskXMLFor(`&quot;`+launcher+`&quot;`, "true")
	if !ssDmnRun(c, ssEHConsoleFlash) {
		t.Error("throttled flash heal: native")
	}

	// The resurrection gate: a tombstone stops everything.
	ssDmnConfig(t, c, `{}`)
	ptQWrite(t, filepath.Join(c.snap, ".daemon-thrash"), "")
	f.queries = 0
	if !ssDmnRun(c, ssEHConsoleFlash) || f.queries != 0 {
		t.Error("tombstoned: no-op")
	}
}

func TestSsDmnLauncherCmd(t *testing.T) {
	got := ssDmnLauncherCmd(`C:\U\a%b\dashboard-server.py`, `C:\U\a%b\logs`)
	for _, want := range []string{
		"@echo off\r\nchcp 65001\r\nREM Token Optimizer dashboard daemon launcher (v5.3.2+).\r\n",
		"set \"DAEMON_SCRIPT=C:\\U\\a%%b\\dashboard-server.py\"\r\nset \"STDOUT_LOG=C:\\U\\a%%b\\logs\\stdout.log\"\r\n",
		"pyw.exe -3 \"%DAEMON_SCRIPT%\" 1>>\"%STDOUT_LOG%\" 2>>\"%STDERR_LOG%\"\r\nif not \"%ERRORLEVEL%\"==\"9009\" exit /b %ERRORLEVEL%\r\n",
		">> \"%STDERR_LOG%\"\r\nexit /b 2\r\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	if n := strings.Count(got, "\r\n"); n != 31 || strings.Count(got, "\n") != n {
		t.Errorf("%d CRLF lines", n)
	}
}
