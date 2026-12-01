package main

// TestStopGolden replays the Stop / SessionEnd golden fixtures recorded from
// the Python runner (native/tests/hook_equivalence_stop.py --record) through
// hkGoldenReplay (rg_golden_test.go). The detached flush worker is replaced by
// a stub; the recorded state keeps only the part of hook-status.json the hook
// itself writes, and masks the keep-warm markers' clocks
// (hook_equivalence_stop.stop_state). Regenerate the fixtures with
//
//	python native/tests/hook_equivalence_stop.py --record native/toidx/testdata/stop

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

var (
	stEndedRe  = regexp.MustCompile(`^snap/kw2-ended-<id><id>$`)
	stEndsRe   = regexp.MustCompile(`^snap/kw2-ends/kw2-ended-<id><id>\.[0-9a-f]{16}$`)
	stEndsTail = regexp.MustCompile(`\.[0-9a-f]{16}$`)
)

// stStatusText is hook_equivalence_stop.status_text.
func stStatusText(t *testing.T, path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	v, err := pyJSONLoads(strings.ReplaceAll(string(data), "\r\n", "\n"))
	if err != nil {
		t.Fatal(err)
	}
	keep := pyObj{}
	if o, ok := v.(pyObj); ok {
		if sp, ok := pyObjGet(o, "stop_payload"); ok {
			if spo, ok := sp.(pyObj); ok {
				res, _ := pyObjGet(spo, "result")
				keep = pyObj{{"stop_payload", pyObj{{"at", "<iso>"}, {"result", res}}}}
			}
		}
	}
	return pyDumpsIndent(keep, true)
}

// stDumpState is hook_equivalence_stop.stop_state.
func stDumpState(t *testing.T, home string) pyObj {
	state := goldenDumpState(t, home)
	filesV, _ := pyObjGet(state, "files")
	list, _ := filesV.([]any)
	for i, f := range list {
		pair := f.([]any)
		name := pair[0].(string)
		switch {
		case stEndedRe.MatchString(name):
			pair[1] = "<ts>" // repr(time.time())
		case stEndsRe.MatchString(name):
			pair[0], pair[1] = stEndsTail.ReplaceAllString(name, ".<id>"), "<ts>"
		case name == ".claude/token-optimizer/hook-status.json":
			pair[1] = stStatusText(t, filepath.Join(home, filepath.FromSlash(name)))
		}
		list[i] = pair
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].([]any)[0].(string) < list[j].([]any)[0].(string) })
	return state
}

func TestStopGolden(t *testing.T) {
	var plan hookPlan
	hkGoldenReplay(t, hkGolden{
		dir: "testdata/stop", envVar: "TOIDX_STOP_FIXTURES", native: "stop-native",
		dump: stDumpState,
		prepare: func(t *testing.T, home, plugin string) {
			plan = hookPlan{kind: planFast, root: plugin, env: []string{"TOKEN_OPTIMIZER_RUNTIME=claude"}}
			old := stSpawn
			stSpawn = func(argv, env []string, cwd string) bool { return true }
			t.Cleanup(func() { stSpawn = old })
		},
		run: func(t *testing.T, data []byte, now time.Time, out *bytes.Buffer) bool {
			return stNativeTo(data, `C:\Python312\python.exe`, plan, now, io.Discard)
		},
	})
}
