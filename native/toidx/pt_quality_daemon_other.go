//go:build !windows

package main

// pt_quality_daemon_other.go: the project targets Windows only; elsewhere a
// due quality tick goes to Python.

type ptQPulse struct{}

func (e *ptQEnv) planDaemonPulse(interp, pluginRoot string) *ptQPulse {
	ptQFail("daemon pulse is only ported for Windows")
	return nil
}

func (e *ptQEnv) runDaemonPulse(p *ptQPulse, remaining func() float64) {}
