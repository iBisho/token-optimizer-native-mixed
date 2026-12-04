package main

// TestFanoutGolden replays the pre-fanout checkpoint golden fixtures recorded
// from the Python hook (native/tests/hook_equivalence_fanout.py --record)
// through hkGoldenReplay (rg_golden_test.go). The recorded state keeps every
// quality cache as parsed JSON with the hook's own clocks masked
// (hook_equivalence_fanout.cache_text). Regenerate the fixtures with
//
//	python native/tests/hook_equivalence_fanout.py --record native/toidx/testdata/fanout

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

var (
	pfCacheRe  = regexp.MustCompile(`^\.claude/token-optimizer/quality-cache-.*\.json$`)
	pfCkStamp  = regexp.MustCompile(`\d{8}-\d{6}-u[0-9a-f]{16}`)
	pfPathSplt = regexp.MustCompile(`[\\/]`)
)

// pfCacheText is hook_equivalence_fanout.cache_text.
func pfCacheText(t *testing.T, path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	v, err := pyJSONLoads(string(data))
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := v.(pyObj); ok {
		if ep, has := pyObjGet(o, "last_checkpoint_epoch"); has {
			if n, isNum := ptQNumOf(ep); isNum && !isBoolVal(ep) &&
				math.Abs(n.float()-float64(time.Now().UnixNano())/1e9) < 86400 {
				o = pyObjSet(o, "last_checkpoint_epoch", "<epoch>")
			}
		}
		if h, has := pyObjGet(o, "milestone_history"); has {
			if list, isList := h.([]any); isList {
				for _, it := range list {
					if m, isObj := it.(pyObj); isObj {
						if tr, _ := pyObjGet(m, "trigger"); tr == "milestone-pre-fanout" {
							for i := range m {
								if m[i].k == "timestamp" {
									m[i].v = "<iso>"
								}
							}
						}
					}
				}
			}
		}
		if cp, has := pyObjGet(o, "last_checkpoint_path"); has {
			if s, isStr := cp.(string); isStr && strings.Contains(s, "checkpoints") && strings.HasSuffix(s, ".md") {
				parts := pfPathSplt.Split(s, -1)
				o = pyObjSet(o, "last_checkpoint_path", "<ck>/"+pfCkStamp.ReplaceAllString(parts[len(parts)-1], "<ts>-u<id>"))
			}
		}
		v = o
	}
	return pyDumpsIndent(v, true)
}

func isBoolVal(v any) bool { _, ok := v.(bool); return ok }

// pfDumpState is hook_equivalence_fanout.fanout_state.
func pfDumpState(t *testing.T, home string) pyObj {
	state := goldenDumpState(t, home)
	filesV, _ := pyObjGet(state, "files")
	list, _ := filesV.([]any)
	for i, f := range list {
		pair := f.([]any)
		if name := pair[0].(string); pfCacheRe.MatchString(name) {
			pair[1] = pfCacheText(t, filepath.Join(home, filepath.FromSlash(name)))
		}
		list[i] = pair
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].([]any)[0].(string) < list[j].([]any)[0].(string) })
	return state
}

func TestFanoutGolden(t *testing.T) {
	hkGoldenReplay(t, hkGolden{
		dir: "testdata/fanout", envVar: "TOIDX_FANOUT_FIXTURES", native: "fanout-native",
		dump: pfDumpState,
		run: func(t *testing.T, data []byte, now time.Time, out *bytes.Buffer) bool {
			return pfNativeTo(data, now)
		},
	})
}

func TestPfDumpStateMasks(t *testing.T) {
	home := t.TempDir()
	p := filepath.Join(home, ".claude", "token-optimizer", "quality-cache-s.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o777); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	text := `{"score": 60.5, "last_checkpoint_epoch": ` + pyFloatStr(float64(now)) + `, "milestone_history": [` +
		`{"trigger": "milestone-edit-batch", "timestamp": "2026-01-01T00:00:00+00:00"}, ` +
		`{"trigger": "milestone-pre-fanout", "timestamp": "2026-12-04T10:00:00.5+00:00"}], ` +
		`"last_checkpoint_path": "C:\\h\\.claude\\token-optimizer\\checkpoints\\s-20261204-100000-u0123456789abcdef-milestone-pre-fanout.md"}`
	if err := os.WriteFile(p, []byte(text), 0o666); err != nil {
		t.Fatal(err)
	}
	got := pfCacheText(t, p)
	want := "{\n  \"score\": 60.5,\n  \"last_checkpoint_epoch\": \"<epoch>\",\n  \"milestone_history\": [\n    {\n      \"trigger\": \"milestone-edit-batch\",\n" +
		"      \"timestamp\": \"2026-01-01T00:00:00+00:00\"\n    },\n    {\n      \"trigger\": \"milestone-pre-fanout\",\n      \"timestamp\": \"<iso>\"\n    }\n  ],\n" +
		"  \"last_checkpoint_path\": \"<ck>/s-<ts>-u<id>-milestone-pre-fanout.md\"\n}"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
