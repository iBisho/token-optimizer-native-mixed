package main

// ss_config.go: lifecycle._read_config_flag / _write_config_flag for the
// SessionStart blocks (any JSON value, not only the int the daemon pulse
// writes; the quality tick's version is pt_quality_daemon_windows.go).

import (
	"os"
	"path/filepath"
	"strings"
)

// ssConfigLockTimeout is _CONFIG_LOCK_TIMEOUT_S (the same 75 ms as the quality
// tick's ptQConfigLockTimeout, which lives in a Windows-only file).
const ssConfigLockTimeout = 0.075

// readConfigFlag is _read_config_flag(key, default) on a local host.
func (c *ssCtx) readConfigFlag(key string, def any) any {
	return c.env.readConfigFlag(key, def)
}

// writeConfigFlag is _write_config_flag(key, value): merge one flag into
// config.json under the 75 ms config lease, via a temp file and os.replace
// (text-mode newlines: CRLF on Windows). Non-fatal on I/O errors.
func (c *ssCtx) writeConfigFlag(key string, value any) {
	cfgPath := c.env.configPath()
	dir := filepath.Dir(cfgPath)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return
	}
	l := newPtLease(filepath.Join(dir, ".config.lease"), ssConfigLockTimeout, true)
	if c.dl != nil {
		l.deadline = ptLeaseDeadline(c.dl.remaining)
	}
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
