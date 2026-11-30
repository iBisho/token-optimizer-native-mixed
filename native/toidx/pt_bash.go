package main

// pt_bash.go: bash_compress_hook and the PostToolUseFailure thrash guard.
// Not ported yet: every Bash payload and every failure event goes to Python.

type ptBashJob struct{}

func (j *ptBashJob) needsSnap() bool   { return false }
func (j *ptBashJob) needsStatus() bool { return false }
func (j *ptBashJob) run(*ptRun) string { return "" }

func ptBashPlan(map[string]any) (*ptBashJob, bool) { return nil, false }

func ptPlanFailure(map[string]any) *ptPlanned { return nil }
