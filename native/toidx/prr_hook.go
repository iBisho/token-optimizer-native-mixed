package main

// prr_hook.go: the PreToolUse:Read hook (hooks.json runs
// `run.py skills/token-optimizer/scripts/read_cache.py --quiet` on every Read)
// answered by toidx itself when the plan (prr_plan.go) is certain of the
// outcome of every step read_cache.main takes. Anything else, and every call
// the plan cannot judge exactly, goes to the Python hook with the stdin bytes
// toidx already read, as posttool.go does.
//
// What stays in Python (each a hand-off reason in the log, see prr_plan.go):
// every deny the hook can emit (structure map of an unchanged re-read, delta
// diff of a changed file, code-map outline, big non-code preview, the
// .contextignore block, mode=block), the first-read skeleton / periphery
// measurement for structure-supported files of 16 KB to 2 MB, and the odd
// shapes of payloads, files and store rows. Native: the allow paths (first
// reads, ranged and other-range reads, unchanged re-reads Python lets through,
// duplicate tool ids, binary-ingestion warnings) with every row, file and
// byte they leave behind.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	prrScriptRel = "skills/token-optimizer/scripts/read_cache.py"
	// hook_io.read_stdin_hook_input(1_000_000) stops reading at this many bytes.
	prrStdinCap = 1_000_000
	// hook_runtime.BUDGET_PRETOOL: module_runner arms a silent deadline that
	// ends the process with exit code 0 and no output.
	prrBudgetS = 0.75
)

// prrNativePins: one pin per Python module the native Read hook reproduces, as
// git blob ids of their LF text. A change to any of them makes toidx hand every
// Read to Python until the port is checked against the new code and the id
// updated (TestPreReadNativePins fails meanwhile).
var prrNativePins = []struct{ rel, blob string }{
	{"hooks/module_runner.py", "0a85e520db5d6d152189b570df46176f2eb18162"},
	{"skills/token-optimizer/scripts/read_cache.py", "83d1e306170737d99cac756798bc8960828d96f0"},
	{"skills/token-optimizer/scripts/hook_io.py", "b26f3b1d2b36828f3d88cefb11b69c9d33a70ee6"},
	{"skills/token-optimizer/scripts/hook_runtime.py", "165a2b2f307061db2637ea87cbfe34124e8163d1"},
	{"skills/token-optimizer/scripts/plugin_env.py", "2c58ced1fb7dff76e3010dfde2fb95cf579912d4"},
	{"skills/token-optimizer/scripts/runtime_env.py", "c955e317e4ad7112b06820fedfcffe4454d2cf52"},
	{"skills/token-optimizer/scripts/session_store.py", "24f2399759c16e32a94780a3f956f0afd1f117eb"},
	{"skills/token-optimizer/scripts/session_store_guard.py", "07805f96d77d565730ce17c64d0ec612c5283bda"},
	{"skills/token-optimizer/scripts/_measure/session_store_spool.py", "d3959a6686b8ca83ce06bafe59502c349a977b42"},
	{"skills/token-optimizer/scripts/reset_epoch.py", "88f91c24794995d4b7a48097bfc7143c4a2205c8"},
	// the hint claim (prr_hint.go) and the compaction reset (prr_compact.go)
	{"skills/token-optimizer/scripts/hint_paths.py", "f4487ee13048691d3e4d9173cce90b4a505eb3c7"},
	{"skills/token-optimizer/scripts/hook_provenance.py", "aa5b412c7e150e321cf1f27f6b75bba0ec3552ba"},
	{"skills/token-optimizer/scripts/_measure/context_reset_marker.py", "1f7a5e0e4186e3fa523aa06151d5abb0be32e496"},
	{"skills/token-optimizer/scripts/_measure/lease_candidate_cleanup.py", "87b8e0ceb422b8223ebc85ac74599ace133dc1e6"},
	{"skills/token-optimizer/scripts/delta_diff.py", "f02cf83135fb5c42ab156076adaf71e8319e7333"},
	{"skills/token-optimizer/scripts/delta_serve.py", "9e5650896a077c6859c9efcffd48fb8de1d75bf6"},
	{"skills/token-optimizer/scripts/codemap_reread.py", "275c76dae5989299ba1c4c9d6acfc9201936f9a9"},
	{"skills/token-optimizer/scripts/codemap_ledger.py", "f47a501acaf10b5400a9e4b45056b8f71b6cffbf"},
	{"skills/token-optimizer/scripts/big_noncode_read.py", "f67e9c65b33c0fd61b78f4405bbade52aa3a26e5"},
	{"skills/token-optimizer/scripts/structure_map.py", "08487422d10b583c2bc05b2334df5b19c168a5d8"},
	{"skills/token-optimizer/scripts/token_estimate.py", "da7b72a1d1cadaca1fc1a7e726d79b60ea3c7ff9"},
	{"skills/token-optimizer/scripts/context_pressure.py", "b1f2ed263a485440c2d6997b2a54a460c0f6566f"},
	{"skills/token-optimizer/scripts/credential_patterns.py", "371c777a094966e8037d52f71fb344feea923bdd"},
	{"skills/token-optimizer/scripts/credential_url_patterns.py", "2bfdae5013612a4503028aab92c56fcafc009515"},
	{"skills/token-optimizer/scripts/compact_markers.py", "1af56a569ea002ac1cd3c360a51965e7a54f4488"},
	{"skills/token-optimizer/scripts/_measure/structure_funnel.py", "f54f2233338f3339dda086cfd5f656ebacacb048"},
	{"skills/token-optimizer/scripts/detectors/pdf_ingestion.py", "387ee7bac880da7c9455d55e1c5a21a5552cc719"},
	// the savings row (prr_savings.go) and the shadow measurement (prr_shadow.go)
	{"skills/token-optimizer/scripts/_measure/pricing.py", "f672487a33fa4f9d54217407bcc1b6451b9cc27d"},
	{"skills/token-optimizer/scripts/_measure/savings.py", "a8f2828039302f4cd7334340b7acf4ce199a378b"},
	{"skills/token-optimizer/scripts/_measure/sessions.py", "ee70a0ca04dfb7efebf59120d80003938851a23e"},
	{"skills/token-optimizer/scripts/_measure/quality_archive.py", "0da207f6c46fb5ee0c9c5f1eb835cfc76032bfa5"},
	{"skills/token-optimizer/scripts/_measure/lifecycle.py", "df1c57617dcde9f5234f49108fd72a1671bb4ce0"},
	{"skills/token-optimizer/scripts/_measure/periphery_exposure.py", "1b3951c384e69eacfd7241bb7edee841d92a2c1f"},
	{"skills/token-optimizer/scripts/compression_log.py", "099968267479c3a1d5126184128fb13d46d40e16"},
}

func prrEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == prrScriptRel && len(scriptArgs) == 1 && scriptArgs[0] == "--quiet"
}

// prrWhy is the reason the current call went to Python ("" = none noted).
var prrWhy string

// prrHandOff notes a reason unless a more specific one is already set.
func prrHandOff(reason string) {
	if prrWhy == "" {
		prrWhy = reason
	}
}

func prrHandOffReason(fallback string) string {
	if prrWhy != "" {
		return prrWhy
	}
	return fallback
}

// prrRecordHandOff appends one "HH:MM:SS reason" line to
// ~/.cache/token-optimizer/native-hook/preread-handoffs-YYYY-MM-DD.log
// (best effort, never fails the hook; day files older than 30 days go).
func prrRecordHandOff(reason string, now time.Time) {
	rec, ok := hookRecordPath()
	if !ok {
		return
	}
	dir := filepath.Dir(rec)
	const prefix = "preread-handoffs-"
	path := filepath.Join(dir, prefix+now.Format("2006-01-02")+".log")
	line := now.Format("15:04:05") + " " + strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return '_'
		}
		return r
	}, reason) + "\n"
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			matches, _ := filepath.Glob(filepath.Join(dir, prefix+"*.log"))
			cutoff := now.AddDate(0, 0, -ptHandOffKeepDays).Format("2006-01-02")
			for _, m := range matches {
				day := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), prefix), ".log")
				if len(day) == len("2006-01-02") && day < cutoff {
					_ = os.Remove(m)
				}
			}
		} else if f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			return
		}
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// runPreRead replaces the planFast spawn for the Read hook.
func runPreRead(interp string, plan hookPlan) int {
	stdin := hookStdin()
	if stdin == nil || os.Getenv("TOKEN_OPTIMIZER_NATIVE_PREREAD") == "0" {
		if _, err := spawnWait(interp, plan.args, plan.env, 120); err != nil {
			return hookNotHandled
		}
		return 0
	}
	in := readHookInput(stdin, prrStdinCap+1, hookStdinSilence, hookStdinTotal)
	now := time.Now()
	ptPluginRoot = plan.root
	ptInterp = interp
	switch {
	case !in.eof:
		prrRecordHandOff("stdin", now) // no EOF in time
	case len(in.buf) >= prrStdinCap:
		prrRecordHandOff("stdin_big", now) // Python cuts the payload there
	case !pinsMatch(plan.root, prrNativePins):
		prrRecordHandOff("pins", now)
	case prrNative(in.buf, now):
		hookTrace("preread-native")
		return 0
	default:
		prrRecordHandOff(prrHandOffReason("plan"), now)
	}
	if _, err := spawnWaitFed(interp, plan.args, plan.env, 120, in.feed); err != nil {
		// Never started. stdin is consumed, so the launcher's own path will
		// read an empty payload (a no-op); it also re-records the interpreter.
		return hookNotHandled
	}
	return 0
}
