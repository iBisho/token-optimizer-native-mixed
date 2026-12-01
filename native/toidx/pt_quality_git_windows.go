//go:build windows

package main

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// ptQGitState is continuity._capture_git_state(cwd): (branch, short sha) or
// nils. Python first reads .git itself (native_index.git_head) and spawns git
// only when it cannot be sure; both give what `git rev-parse HEAD
// --abbrev-ref HEAD` prints, so this always asks git (2 s timeout).
func ptQGitState(cwd string) (branch, sha *string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD", "--abbrev-ref", "HEAD")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: ptQCreateNoWindow}
	if cwd != "" {
		cmd.Dir = cwd
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, nil
	}
	lines := strings.Split(strings.ReplaceAll(out.String(), "\r\n", "\n"), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	if len(lines) < 2 {
		return nil, nil
	}
	if b := strings.TrimSpace(lines[1]); b != "" {
		branch = &b
	}
	if s := strings.TrimSpace(lines[0]); s != "" {
		if len(s) > 7 {
			s = s[:7]
		}
		sha = &s
	}
	return branch, sha
}
