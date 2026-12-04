package main

// TestPromptGolden replays the UserPromptSubmit golden fixtures recorded from
// the Python runner (native/tests/hook_equivalence_prompt.py --record)
// in-process: it rebuilds each scenario's home, feeds the payloads to the
// native entry, and compares the path taken, stdout and the dump_state of the
// home with what Python produced. Regenerate the fixtures with
//
//	python native/tests/hook_equivalence_prompt.py --record native/toidx/testdata/prompt

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const promptGoldenDir = "testdata/prompt"

func TestPromptGolden(t *testing.T) {
	dir := promptGoldenDir
	if o := os.Getenv("TOIDX_GOLDEN_PROMPT_FIXTURES"); o != "" {
		dir = o // a freshly recorded set (e.g. a CI artifact) without touching testdata
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(files) == 0 {
		t.Skip("no prompt golden fixtures yet (record them with hook_equivalence_prompt.py --record)")
	}
	repoRoot, _ := filepath.Abs(filepath.Join("..", ".."))
	if r, ok := ptResolveExisting(repoRoot); ok {
		repoRoot = r
	}
	for _, f := range files {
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
			if gb, _ := pyObjGet(fx, "golden_base"); gb == nil || pyDumps(gb, false, false) != "2" {
				t.Skip("recorded with an older base layout: re-record")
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
			// The quality tick resolves measure.py under the plugin root (self-heal,
			// daemon pulse); only its path matters, never its contents.
			if err := os.WriteFile(filepath.Join(plugin, "skills", "token-optimizer", "scripts", "measure.py"), nil, 0o666); err != nil {
				t.Fatal(err)
			}
			roots := []goldenRoot{{"home", home}, {"work", work}, {"plugin", plugin}}
			// The price table the resume_lean credit and the cold-guard warning are
			// priced from (prompt_root in the recorder).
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
			pre, _ := pyObjGet(fx, "pre")
			goldenRebuild(t, home, pre.([]any), roots)
			env, _ := pyObjGet(fx, "env")
			goldenEnv(t, home, plugin, env.(pyObj))
			ptPluginRoot, ptInterp = plugin, "python"
			defer func() { ptPluginRoot, ptInterp, ptRawPayload = "", "", nil }()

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
				if upsNativeTo(data, time.Now(), &out, &errb) {
					taken = "prompt-native"
				} else {
					taken = "fast"
					t.Logf("call %d handed off: %s", i+1, upsHandOffReason("(no reason noted)"))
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
				if got := goldenMask(out.String(), roots); got != string(want) {
					t.Errorf("call %d stdout:%s", i+1, goldenDiffWindow(string(want), got))
				}
			}
			if taken != expected {
				t.Fatalf("path %s, the fixture expects %s (%s)", taken, expected, upsHandOffReason("no reason noted"))
			}
			if taken == "fast" {
				return // handed off: nothing was written
			}
			wantState, _ := pyObjGet(fx, "state")
			got := goldenMaskTree(goldenDumpState(t, home), roots)
			if d := goldenFirstDiff("state", wantState, got); d != "" {
				t.Errorf("dump_state differs at %s", d)
			}
		})
	}
}
