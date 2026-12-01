//go:build !windows

package main

// ptQGitState: the project targets Windows only; elsewhere a checkpoint
// capture goes to Python.
func ptQGitState(cwd string) (branch, sha *string) {
	ptQFail("git state is only ported for Windows")
	return nil, nil
}
