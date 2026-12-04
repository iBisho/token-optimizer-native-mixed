package main

// TestGuardGolden replays the refetch_guard golden fixtures recorded from the
// Python hook (native/tests/hook_equivalence_guard.py --record) in-process.
// hkGoldenReplay is the replay loop the Stop fixtures share (st_golden_test.go);
// it reuses the recording harness of posttool_golden_test.go (golden base, home
// rebuild, state dump and masks). Regenerate the fixtures with
//
//	python native/tests/hook_equivalence_guard.py --record native/toidx/testdata/guard

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

type hkGolden struct {
	dir     string // fixture dir (relative to the package)
	envVar  string // names another fixture dir (e.g. a CI artifact)
	native  string // the path label of a native answer
	dump    func(t *testing.T, home string) pyObj
	prepare func(t *testing.T, home, plugin string)
	// run answers one payload natively (true) or hands it off (false).
	run func(t *testing.T, data []byte, now time.Time, out *bytes.Buffer) bool
}

var (
	hkISONowRe   = regexp.MustCompile(`<isonow-([0-9]+)>`)
	hkEpochNowRe = regexp.MustCompile(`<epochnow-([0-9]+)>`)
	// manifest timestamps written with a Z suffix or with no offset (UTC wall time)
	hkISOFormRe = regexp.MustCompile(`<isonow(Z|naive)-([0-9]+)>`)
)

// hkRelClocks puts the replay's clock back into the seeded files
// (hook_equivalence_guard.rel_clocks).
func hkRelClocks(pre []any, now time.Time) {
	for _, e := range pre {
		o, ok := e.(pyObj)
		if !ok {
			continue
		}
		for i := range o {
			if o[i].k != "text" {
				continue
			}
			s, isStr := o[i].v.(string)
			if !isStr {
				continue
			}
			s = hkISONowRe.ReplaceAllStringFunc(s, func(m string) string {
				n, _ := strconv.ParseInt(hkISONowRe.FindStringSubmatch(m)[1], 10, 64)
				return rdPyISOUTC(now.Add(-time.Duration(n) * time.Second))
			})
			s = hkISOFormRe.ReplaceAllStringFunc(s, func(m string) string {
				g := hkISOFormRe.FindStringSubmatch(m)
				n, _ := strconv.ParseInt(g[2], 10, 64)
				iso := rdPyISOUTC(now.Add(-time.Duration(n) * time.Second))
				if g[1] == "Z" {
					return strings.TrimSuffix(iso, "+00:00") + "Z"
				}
				return strings.TrimSuffix(iso, "+00:00")
			})
			s = hkEpochNowRe.ReplaceAllStringFunc(s, func(m string) string {
				n, _ := strconv.ParseInt(hkEpochNowRe.FindStringSubmatch(m)[1], 10, 64)
				return pyFloatStr(float64(now.UnixNano())/1e9 - float64(n))
			})
			o[i].v = s
		}
	}
}

func hkGoldenReplay(t *testing.T, g hkGolden) {
	dir := g.dir
	if o := os.Getenv(g.envVar); o != "" {
		dir = o
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(files) == 0 {
		t.Skipf("no golden fixtures yet in %s", dir)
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
				t.Skip("recorded with an older base layout: re-record the fixtures")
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
			// The hooks resolve measure.py under the plugin root; only its path matters.
			if err := os.WriteFile(filepath.Join(plugin, "skills", "token-optimizer", "scripts", "measure.py"), nil, 0o666); err != nil {
				t.Fatal(err)
			}
			roots := []goldenRoot{{"home", home}, {"work", work}, {"plugin", plugin}}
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
			hkRelClocks(pre.([]any), time.Now())
			goldenRebuild(t, home, pre.([]any), roots)
			env, _ := pyObjGet(fx, "env")
			goldenEnv(t, home, plugin, env.(pyObj))
			ptPluginRoot = plugin
			defer func() { ptPluginRoot, ptWhy = "", "" }()
			if g.prepare != nil {
				g.prepare(t, home, plugin)
			}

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
				var out bytes.Buffer
				ptWhy = ""
				if g.run(t, data, time.Now(), &out) {
					taken = g.native
				} else {
					taken = "fast"
					t.Logf("call %d handed off: %s", i+1, ptHandOffReason("(no reason noted)"))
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
			got := goldenMaskHashes(goldenMaskTree(g.dump(t, home), roots), goldenHashMasks(work, workNames))
			if d := goldenFirstDiff("state", wantState, got); d != "" {
				t.Errorf("dump_state differs at %s", d)
			}
		})
	}
}

func TestGuardGolden(t *testing.T) {
	hkGoldenReplay(t, hkGolden{
		dir: "testdata/guard", envVar: "TOIDX_GUARD_FIXTURES", native: "guard-native",
		dump: func(t *testing.T, home string) pyObj { return goldenDumpState(t, home) },
		run: func(t *testing.T, data []byte, now time.Time, out *bytes.Buffer) bool {
			return rgNativeTo(data, now, out)
		},
	})
}
