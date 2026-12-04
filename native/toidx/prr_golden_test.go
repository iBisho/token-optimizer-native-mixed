package main

// TestPreReadGolden replays the PreToolUse:Read golden fixtures recorded from
// the Python hook (native/tests/hook_equivalence_pre_read.py --record) in-process:
// it rebuilds each scenario's home, feeds the payloads to the native entry
// (prrNativeTo), and compares the path taken, stdout and the dump of the home
// with what Python produced. Regenerate the fixtures with
//
//	python native/tests/hook_equivalence_pre_read.py --record native/toidx/testdata/pre-read
//
// It reuses the recording harness of posttool_golden_test.go (golden base,
// home rebuild, state dump and masks).

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

const prrGoldenDir = "testdata/pre-read"

var (
	prrDecisionTSRe = regexp.MustCompile(`"ts": [0-9.eE+-]+`)
	prrFunnelTSRe   = regexp.MustCompile(`"timestamp":[0-9.eE+-]+`)
)

// prrDumpState is goldenDumpState with the two telemetry jsonl files the hook
// appends to read as text, their clocks masked (hook_equivalence_pre_read.pre_state).
func prrDumpState(t *testing.T, home string) pyObj {
	state := goldenDumpState(t, home)
	files, _ := pyObjGet(state, "files")
	list, _ := files.([]any)
	for i, f := range list {
		pair := f.([]any)
		name := pair[0].(string)
		if !strings.HasSuffix(name, ".jsonl") || !(strings.Contains(name, "read-cache/decisions/") ||
			strings.HasSuffix(name, "diagnostics/structure_funnel.jsonl") || strings.HasSuffix(name, "diagnostics/periphery_exposures.jsonl") ||
			strings.HasSuffix(name, "diagnostics/unexpected_tool_invocations.jsonl")) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		text = prrDecisionTSRe.ReplaceAllString(text, `"ts": 0.0`)
		text = prrFunnelTSRe.ReplaceAllString(text, `"timestamp":0.0`)
		list[i] = []any{name, text}
	}
	// the shadow marker in session_meta carries its own repr(time.time())
	dbs, _ := pyObjGet(state, "db")
	for _, d := range dbs.(pyObj) {
		rows, _ := pyObjGet(d.v.(pyObj), "rows")
		for _, tbl := range rows.(pyObj) {
			for _, row := range tbl.v.([]any) {
				cells := row.([]any)
				for k, c := range cells {
					if s, ok := c.(string); ok {
						cells[k] = prrDecisionTSRe.ReplaceAllString(s, `"ts": 0.0`)
					}
				}
				// a Read of a file a code-map lookup covered: (event id, path, time.time())
				if tbl.k == "codemap_reads" && len(cells) == 3 {
					cells[2] = "<ts>"
				}
			}
		}
	}
	return state
}

func TestPreReadGolden(t *testing.T) {
	dir := prrGoldenDir
	if o := os.Getenv("TOIDX_PREREAD_FIXTURES"); o != "" {
		dir = o // a freshly recorded set (e.g. a CI artifact) without touching testdata
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(files) == 0 {
		t.Skip("no pre-read golden fixtures yet (record them with hook_equivalence_pre_read.py --record)")
	}
	repoRoot, _ := filepath.Abs(filepath.Join("..", ".."))
	if r, ok := ptResolveExisting(repoRoot); ok {
		repoRoot = r
	}
	workDef := pyObj{}
	if raw, err := os.ReadFile(filepath.Join(dir, "_work.json")); err == nil {
		v, err := pyJSONLoads(string(raw))
		if err != nil {
			t.Fatal(err)
		}
		workDef = v.(pyObj)
	}
	for _, f := range files {
		if filepath.Base(f) == "_work.json" {
			continue
		}
		f := f
		t.Run(strings.TrimSuffix(filepath.Base(f), ".json"), func(t *testing.T) {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			v, err := pyJSONLoads(string(raw))
			if err != nil {
				t.Fatal(err)
			}
			fx := v.(pyObj)
			if gb, _ := pyObjGet(fx, "golden_base"); gb != nil && goldenInt(gb) != 2 {
				t.Skip("recorded with an older base layout: re-record with hook_equivalence_pre_read.py --record")
			}
			if wo, _ := pyObjGet(fx, "windows_only"); wo == true && runtime.GOOS != "windows" {
				t.Skip("recorded on Windows with paths, CRLF text files or backslashes")
			}
			base, err := goldenPrepare(repoRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				for _, c := range goldenChildren {
					_ = goldenRemoveChild(base, c)
				}
			})
			home, work, plugin := filepath.Join(base, "home"), filepath.Join(base, "work"), filepath.Join(base, "plugin")
			for _, d := range []string{filepath.Join(home, "snap"), work, filepath.Join(plugin, "skills", "token-optimizer", "scripts")} {
				if err := os.MkdirAll(d, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			roots := []goldenRoot{{"home", home}, {"work", work}, {"plugin", plugin}}
			// the price table the savings rows are priced from (pre_root in the recorder)
			priceDir := filepath.Join(plugin, "skills", "token-optimizer", "pricing")
			if err := os.MkdirAll(priceDir, 0o777); err != nil {
				t.Fatal(err)
			}
			prices, err := os.ReadFile(filepath.Join(repoRoot, "skills", "token-optimizer", "pricing", "prices.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(priceDir, "prices.json"), prices, 0o666); err != nil {
				t.Fatal(err)
			}
			if wf, ok := pyObjGet(workDef, "files"); ok {
				mt, _ := pyObjGet(workDef, "mtime_ns")
				ts := time.Unix(0, goldenInt(mt))
				for _, kv := range wf.(pyObj) {
					data, err := goldenBytes(kv.v, nil)
					if err != nil {
						t.Fatal(err)
					}
					p := filepath.Join(work, kv.k)
					if err := os.WriteFile(p, data, 0o666); err != nil {
						t.Fatal(err)
					}
					_ = os.Chtimes(p, ts, ts)
				}
			}
			pre, _ := pyObjGet(fx, "pre")
			goldenRebuild(t, home, pre.([]any), roots)
			env, _ := pyObjGet(fx, "env")
			goldenEnv(t, home, plugin, env.(pyObj))
			deadline := prrDeadlineExit
			prrDeadlineExit = func() {} // a slow machine must not end the test binary
			ptPluginRoot = plugin
			defer func() { prrDeadlineExit, ptPluginRoot = deadline, "" }()

			payloads, _ := pyObjGet(fx, "payloads")
			stdouts, _ := pyObjGet(fx, "stdouts")
			codes, _ := pyObjGet(fx, "codes")
			expected := goldenStr(fx, "expected_path")
			taken := ""
			for i, pv := range payloads.([]any) {
				data, err := goldenBytes(pv, roots)
				if err != nil {
					t.Fatal(err)
				}
				var out, errb bytes.Buffer
				if prrNativeTo(data, time.Now(), &out, &errb) {
					taken = "preread-native"
				} else {
					taken = "fast"
					t.Logf("call %d handed off: %s", i+1, prrHandOffReason("(no reason noted)"))
				}
				last := i == len(payloads.([]any))-1
				if taken == "fast" {
					if !last {
						t.Skipf("call %d goes to Python, so the calls after it cannot be replayed in-process", i+1)
					}
					break
				}
				if c := goldenInt(codes.([]any)[i]); c != 0 {
					t.Errorf("call %d: Python exited %d, the native path exits 0", i+1, c)
				}
				want, _ := goldenBytes(stdouts.([]any)[i], nil)
				// Python's text-mode stdout writes CRLF; the fixture holds LF
				if got := goldenMask(strings.ReplaceAll(out.String(), "\r\n", "\n"), roots); got != string(want) {
					t.Errorf("call %d stdout:%s", i+1, goldenDiffWindow(string(want), got))
				}
			}
			if taken != expected {
				t.Fatalf("path %s, the fixture expects %s", taken, expected)
			}
			if taken == "fast" {
				return // handed off: nothing was written
			}
			wantState, _ := pyObjGet(fx, "state")
			var workNames []string
			if wf, ok := pyObjGet(workDef, "files"); ok {
				for _, kv := range wf.(pyObj) {
					workNames = append(workNames, kv.k)
				}
			}
			got := goldenMaskHashes(goldenMaskTree(prrDumpState(t, home), roots), goldenHashMasks(work, workNames))
			if d := goldenFirstDiff("state", wantState, got); d != "" {
				t.Errorf("dump_state differs at %s", d)
			}
		})
	}
}
