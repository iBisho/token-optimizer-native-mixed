package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPtQualityCohortTripwire(t *testing.T) {
	snap := t.TempDir()
	if write, ok := ptQPlanCohortTripwire(snap, ptNow()); !ok || !write {
		t.Fatalf("no sidecar: write=%v ok=%v", write, ok)
	}
	side := filepath.Join(snap, ptQTripwireSidecar)
	ptQWrite(t, side, `{"demoted": [["py", "large"], ["go", "small"], ["py", "large"]], "edit_rates": {"x": 1}, `+
		`"promoted_at": {"rs|mid": 5}, "basis": {"x": "full_gate"}, "_cached_ts": 10}`)
	if write, _ := ptQPlanCohortTripwire(snap, ptNow()); !write {
		t.Fatal("a stale sidecar must be rewritten")
	}
	ptQRunCohortTripwire(snap, nil)
	data, _ := os.ReadFile(side)
	want := `{"demoted": [["go", "small"], ["py", "large"]], "edit_rates": {}, "promoted_at": {"rs|mid": 5}, "basis": {}, "_cached_ts": `
	if !strings.HasPrefix(string(data), want) {
		t.Errorf("sidecar %s", data)
	}
	if write, _ := ptQPlanCohortTripwire(snap, ptNow()); write {
		t.Error("a fresh sidecar must be left alone")
	}
	if _, err := os.Stat(filepath.Join(snap, ptQTripwireLock)); err != nil {
		t.Error("the lease tombstone stays, as LeaseLock leaves it")
	}
	ptQWrite(t, side, `{"demoted": "x"}`)
	if write, _ := ptQPlanCohortTripwire(snap, ptNow()); !write {
		t.Error("a corrupt sidecar forces a recompute")
	}
	ptQRunCohortTripwire(snap, nil)
	if data, _ := os.ReadFile(side); !strings.HasPrefix(string(data), `{"demoted": [], "edit_rates": {}, "promoted_at": {}, "basis": {}, "_cached_ts": `) {
		t.Errorf("after a corrupt sidecar: %s", data)
	}
}
