package main

// TestSessionStartGolden replays the SessionStart golden fixtures recorded from
// the Python runner (native/tests/hook_equivalence_session_start.py --record)
// through hkGoldenReplay (rg_golden_test.go). The state dump keeps settings.json,
// CLAUDE.md and the config files as masked text instead of their size
// (hook_equivalence_session_start.ss_state). Regenerate the fixtures with
//
//	python native/tests/hook_equivalence_session_start.py --record native/toidx/testdata/session-start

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
	ssMaskISO   = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:[+-]\d\d:?\d\d|Z)?`)
	ssMaskMS    = regexp.MustCompile(`\b1\d{12}\b`)
	ssMaskEpoch = regexp.MustCompile(`\b1\d{9}(?:\.\d+)?\b`)
	ssContentRe = []*regexp.Regexp{
		regexp.MustCompile(`^\.claude/settings\.json$`),
		regexp.MustCompile(`^\.claude/CLAUDE\.md$`),
		regexp.MustCompile(`^\.claude/token-optimizer/config\.json$`),
		regexp.MustCompile(`^snap/config/[^/]+\.json$`),
	}
)

var (
	// ssShapeRe and ssDigitsRe are SHAPE and DIGITS of the harness: the other JSON files under snap/ are
	// compared as masked text with every run of digits collapsed.
	ssShapeRe  = regexp.MustCompile(`^snap/.*\.jsonl?$`)
	ssDigitsRe = regexp.MustCompile(`[0-9]+`)
)

// ssMaskText is hook_equivalence_session_start.mask_text.
func ssMaskText(text, home string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	for _, s := range []string{strings.ReplaceAll(home, `\`, `\\`), home} {
		text = strings.ReplaceAll(text, s, "<home>")
	}
	text = ssMaskISO.ReplaceAllString(text, "<iso>")
	text = ssMaskMS.ReplaceAllString(text, "<ms>")
	return ssMaskEpoch.ReplaceAllString(text, "<epoch>")
}

// ssDumpState is hook_equivalence_session_start.ss_state.
func ssDumpState(t *testing.T, home string) pyObj {
	state := goldenDumpState(t, home)
	filesV, _ := pyObjGet(state, "files")
	list, _ := filesV.([]any)
	for i, f := range list {
		pair := f.([]any)
		name := pair[0].(string)
		content := false
		for _, rx := range ssContentRe {
			content = content || rx.MatchString(name)
		}
		if !content && ssShapeRe.MatchString(name) {
			data, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(name)))
			if err != nil {
				t.Fatal(err)
			}
			pair[1] = ssDigitsRe.ReplaceAllString(ssMaskText(string(data), home), "#")
			list[i] = pair
			continue
		}
		for _, rx := range ssContentRe {
			if rx.MatchString(name) {
				data, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(name)))
				if err != nil {
					t.Fatal(err)
				}
				pair[1] = ssMaskText(string(data), home)
				break
			}
		}
		list[i] = pair
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].([]any)[0].(string) < list[j].([]any)[0].(string) })
	return state
}

func TestSessionStartGolden(t *testing.T) {
	var plan hookPlan
	hkGoldenReplay(t, hkGolden{
		dir: "testdata/session-start", envVar: "TOIDX_SESSION_START_FIXTURES", native: "sessionstart-native",
		dump: ssDumpState,
		prepare: func(t *testing.T, home, plugin string) {
			plan = hookPlan{kind: planFast, root: plugin, env: []string{"TOKEN_OPTIMIZER_RUNTIME=claude"}}
			t.Setenv("TOKEN_OPTIMIZER_NATIVE_SESSIONSTART", "1")
			ssTestStubSpawns(t)
		},
		run: func(t *testing.T, data []byte, now time.Time, out *bytes.Buffer) bool {
			return ssNativeTo(data, `C:\Python312\python.exe`, plan, now, out, io.Discard)
		},
	})
}
