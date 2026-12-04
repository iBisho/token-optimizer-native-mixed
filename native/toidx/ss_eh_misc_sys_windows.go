//go:build windows

package main

// ss_eh_misc_sys_windows.go: the Windows primitives the housekeeping blocks
// of ensure-health need: subprocess.Popen with explicit creation flags,
// shutil.which, CreateProcess's search for a bare program name,
// msvcrt.locking(fd, LK_NBLCK, 1) on byte 0, and
// lease_candidate_cleanup.owner_is_gone.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// ssWinSpawnFlags starts argv with the given creation flags, stdin DEVNULL
// and stdout/stderr on out (nil: DEVNULL). It returns the child pid.
func ssWinSpawnFlags(argv, env []string, cwd string, flags uint32, out *os.File) (int, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = cwd
	if out != nil {
		cmd.Stdout, cmd.Stderr = out, out
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

// ssWinPathExt is os.getenv("PATHEXT") or shutil's default, split.
func ssWinPathExt(c *ssCtx) []string {
	src, _ := c.env.env("PATHEXT")
	if src == "" {
		src = ".COM;.EXE;.BAT;.CMD;.VBS;.VBE;.JS;.JSE;.WSF;.WSH;.MSC"
	}
	var out []string
	for _, e := range strings.Split(src, ";") {
		if e != "" {
			out = append(out, e)
		}
	}
	return out
}

func ssWinPathDirs(c *ssCtx) []string {
	p, _ := c.env.env("PATH")
	if p == "" {
		return nil
	}
	return strings.Split(p, ";")
}

func ssWinNeedCwd(c *ssCtx) bool {
	_, set := c.env.env("NoDefaultCurrentDirectoryInExePath")
	return !set
}

func ssWinIsFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// ssWinWhich is shutil.which(name) is not None for a bare name on Windows.
func ssWinWhich(c *ssCtx, name string) bool {
	exts := ssWinPathExt(c)
	files := []string{}
	lname := strings.ToLower(name)
	hasExt := false
	for _, e := range exts {
		if strings.HasSuffix(lname, strings.ToLower(e)) {
			hasExt = true
		}
	}
	if hasExt {
		files = append(files, name)
	} else {
		for _, e := range exts {
			files = append(files, name+e)
		}
	}
	dirs := ssWinPathDirs(c)
	if ssWinNeedCwd(c) {
		dirs = append([]string{"."}, dirs...)
	}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		for _, f := range files {
			if ssWinIsFile(filepath.Join(d, f)) {
				return true
			}
		}
	}
	return false
}

// ssWinSearchExe is CreateProcess(NULL, "<name> ...")'s search: ".exe" is
// appended to a name without an extension, then the directory of the
// calling program (the Python interpreter), the current directory, the
// system directories, the Windows directory and PATH are tried in order.
func ssWinSearchExe(c *ssCtx, name string) (string, bool) {
	if filepath.Ext(name) == "" {
		name += ".exe"
	}
	var dirs []string
	if c.interp != "" {
		dirs = append(dirs, filepath.Dir(c.interp))
	}
	if ssWinNeedCwd(c) {
		if cwd, err := os.Getwd(); err == nil {
			dirs = append(dirs, cwd)
		}
	}
	if sys, err := windows.GetSystemDirectory(); err == nil {
		dirs = append(dirs, sys)
	}
	if win, err := windows.GetWindowsDirectory(); err == nil {
		dirs = append(dirs, filepath.Join(win, "System"), win)
	}
	dirs = append(dirs, ssWinPathDirs(c)...)
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if p := filepath.Join(d, name); ssWinIsFile(p) {
			return p, true
		}
	}
	return "", false
}

// ssWinFileKey is os.stat(p)'s (st_dev, st_ino, st_mtime_ns) on Windows,
// read eagerly through a handle (Go's FileInfo loads the file id lazily by
// path, which breaks once the file is renamed).
type ssWinFileKey struct {
	vol, hi, lo uint32
	mtime       int64
}

func ssWinStatKey(p string) (ssWinFileKey, bool) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return ssWinFileKey{}, false
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return ssWinFileKey{}, false
	}
	defer windows.CloseHandle(h)
	var d windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &d) != nil {
		return ssWinFileKey{}, false
	}
	return ssWinFileKey{vol: d.VolumeSerialNumber, hi: d.FileIndexHigh, lo: d.FileIndexLow,
		mtime: d.LastWriteTime.Nanoseconds()}, true
}

// ssWinLockByte0 is lseek(fd, 0) + msvcrt.locking(fd, LK_NBLCK, 1): true
// when locked. msvcrt reports every failure as EACCES (busy).
func ssWinLockByte0(f *os.File) bool {
	ol := new(windows.Overlapped)
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol) == nil
}

// ssWinUnlockByte0 is msvcrt.locking(fd, LK_UNLCK, 1) at offset 0.
func ssWinUnlockByte0(f *os.File) {
	ol := new(windows.Overlapped)
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
}

// ssWinOwnerIsGone is lease_candidate_cleanup.owner_is_gone(pid) on Windows
// (an unknown answer counts as alive).
func ssWinOwnerIsGone(pid int64) bool {
	if pid <= 0 {
		return false
	}
	if pid > 0xFFFFFFFF {
		ptQFail("owner pid wider than a DWORD") // ctypes' masking vs ArgumentError: not pinned
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil {
		return false
	}
	return code != 259 // STILL_ACTIVE
}
