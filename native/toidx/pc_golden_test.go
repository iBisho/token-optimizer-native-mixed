package main

// TestCompactGolden replays the compaction golden fixtures recorded from the
// Python hooks (native/tests/hook_equivalence_compact.py --record) through
// hkGoldenReplay (rg_golden_test.go), one suite per command:
//
//	capture   measure.py compact-capture --trigger auto --quiet
//	failure   measure.py compact-capture --trigger stop-failure --quiet
//	dynamic   measure.py dynamic-compact-instructions --quiet
//	clear     read_cache.py --clear --quiet
//	post      measure.py quality-cache --force --quiet
//
// The recorded state keeps every quality cache as parsed JSON with the clocks
// masked (hook_equivalence_compact.mask_cache). Regenerate the fixtures with
//
//	python native/tests/hook_equivalence_compact.py --record native/toidx/testdata/compact
//
// TOIDX_COMPACT_FIXTURES names another parent directory (a CI artifact).

import (
	"bytes"
	"io"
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
	pcCacheRe     = regexp.MustCompile(`^\.claude/token-optimizer/quality-cache-.*\.json$`)
	pcISORe       = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:[+-]\d\d:?\d\d|Z)?`)
	pcCkStamp     = regexp.MustCompile(`\d{8}-\d{6}-u[0-9a-f]{16}`)
	pcPathSplit   = regexp.MustCompile(`[\\/]`)
	pcEpochWindow = 400.0 * 86400
)

// pcMaskCache is hook_equivalence_compact.mask_cache.
func pcMaskCache(v any, now float64) any {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return pcISORe.ReplaceAllString(x, "<iso>")
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = pcMaskCache(e, now)
		}
		return out
	case pyObj:
		out := make(pyObj, len(x))
		for i, kv := range x {
			s, isStr := kv.v.(string)
			switch {
			case kv.k == "progressive_capture_ms" || kv.k == "inode" || kv.k == "device":
				out[i] = pyKV{kv.k, int64(0)}
			case kv.k == "anchor" && isStr:
				out[i] = pyKV{kv.k, "<sha>"}
			case isStr && strings.Contains(s, "checkpoints") && strings.HasSuffix(s, ".md"):
				parts := pcPathSplit.Split(s, -1)
				out[i] = pyKV{kv.k, "<ck>/" + pcCkStamp.ReplaceAllString(parts[len(parts)-1], "<ts>-u<id>")}
			default:
				out[i] = pyKV{kv.k, pcMaskCache(kv.v, now)}
			}
		}
		return out
	}
	if n, isNum := ptQNumOf(v); isNum {
		if math.Abs(n.float()-now) < pcEpochWindow {
			return "<epoch>"
		}
	}
	return v
}

// pcCacheText is hook_equivalence_compact.cache_text.
func pcCacheText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	v, err := pyJSONLoads(string(data))
	if err != nil {
		t.Fatal(err)
	}
	return pyDumpsIndent(pcMaskCache(v, float64(time.Now().UnixNano())/1e9), true)
}

// pcDumpState is hook_equivalence_compact.compact_state.
func pcDumpState(t *testing.T, home string) pyObj {
	state := goldenDumpState(t, home)
	filesV, _ := pyObjGet(state, "files")
	list, _ := filesV.([]any)
	for i, f := range list {
		pair := f.([]any)
		if name := pair[0].(string); pcCacheRe.MatchString(name) {
			pair[1] = pcCacheText(t, filepath.Join(home, filepath.FromSlash(name)))
		}
		list[i] = pair
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].([]any)[0].(string) < list[j].([]any)[0].(string) })
	return state
}

func TestCompactGolden(t *testing.T) {
	for _, suite := range []struct{ label, kind string }{
		{"capture", "capture"}, {"failure", "failure"}, {"dynamic", "dynamic"}, {"clear", "clear"}, {"post", "post"},
	} {
		suite := suite
		t.Run(suite.label, func(t *testing.T) {
			dir := filepath.Join("testdata", "compact", suite.label)
			if root := os.Getenv("TOIDX_COMPACT_FIXTURES"); root != "" {
				dir = filepath.Join(root, suite.label)
			}
			hkGoldenReplay(t, hkGolden{
				dir: dir, native: pcNativeLabel, dump: pcDumpState,
				run: func(t *testing.T, data []byte, now time.Time, out *bytes.Buffer) bool {
					return pcNativeTo(suite.kind, data, "", hookPlan{}, now, out, io.Discard)
				},
			})
		})
	}
}

func TestPcDumpStateMasks(t *testing.T) {
	home := t.TempDir()
	p := filepath.Join(home, ".claude", "token-optimizer", "quality-cache-s.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o777); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	text := `{"score": 60.5, "compactions": 1, "_compact_bumped_at": ` + pyFloatStr(float64(now)-3) + `, "progressive_capture_ms": 812, ` +
		`"history": [{"at": "2026-12-04T10:00:00.5+00:00"}, {"at": "2026-12-04T10:00:00Z", "ok": true}], ` +
		`"last_checkpoint_path": "C:\\h\\.claude\\token-optimizer\\checkpoints\\s-20261204-100000-u0123456789abcdef-stop.md", ` +
		`"inode": 281474978122855, "device": 10974387285115203278, "anchor": "740baa83", "old": 1000000000.0}`
	if err := os.WriteFile(p, []byte(text), 0o666); err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"score\": 60.5,\n  \"compactions\": 1,\n  \"_compact_bumped_at\": \"<epoch>\",\n  \"progressive_capture_ms\": 0,\n" +
		"  \"history\": [\n    {\n      \"at\": \"<iso>\"\n    },\n    {\n      \"at\": \"<iso>\",\n      \"ok\": true\n    }\n  ],\n" +
		"  \"last_checkpoint_path\": \"<ck>/s-<ts>-u<id>-stop.md\",\n  \"inode\": 0,\n  \"device\": 0,\n  \"anchor\": \"<sha>\",\n  \"old\": 1000000000.0\n}"
	if got := pcCacheText(t, p); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
