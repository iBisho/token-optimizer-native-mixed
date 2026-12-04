//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- harness -----------------------------------------------------------------------------

type ssMiscCall struct {
	argv, env []string
	cwd       string
	flags     uint32
	out       bool
}

type ssMiscRig struct {
	t      *testing.T
	b      *upsBox
	c      *ssCtx
	env    map[string]string
	spawns []ssMiscCall
	fail   bool // spawns fail
	which  map[string]bool
	gone   map[int64]bool
}

// newSSMiscRig is a SessionStart context on a temp home with every spawn,
// PATH lookup and process probe replaced by a recording fake.
func newSSMiscRig(t *testing.T) *ssMiscRig {
	t.Helper()
	b := newUPSBox(t)
	r := &ssMiscRig{t: t, b: b, which: map[string]bool{}, gone: map[int64]bool{},
		env: map[string]string{"ProgramData": t.TempDir(), "PATH": `C:\nowhere`}}
	r.c = ssQCtx(t, b, `{"hook_event_name": "SessionStart", "source": "startup", "session_id": "s1"}`)
	r.c.env.lookup = func(k string) (string, bool) {
		if k == "TOKEN_OPTIMIZER_SNAPSHOT_DIR" {
			return b.snap, true
		}
		v, ok := r.env[k]
		return v, ok
	}
	r.c.env.cwd = t.TempDir()
	r.c.plan.env = []string{"PATH=C:\\nowhere", "TOKEN_OPTIMIZER_HOOK=1"}

	oSpawn, oFlags, oWhich, oSearch, oGone := ssMiscSpawn, ssMiscSpawnFlags, ssMiscWhich, ssMiscSearchExe, ssMiscOwnerIsGone
	t.Cleanup(func() {
		ssMiscSpawn, ssMiscSpawnFlags, ssMiscWhich, ssMiscSearchExe, ssMiscOwnerIsGone = oSpawn, oFlags, oWhich, oSearch, oGone
	})
	ssMiscSpawn = func(argv, env []string, cwd string) bool {
		r.spawns = append(r.spawns, ssMiscCall{argv: argv, env: env, cwd: cwd})
		return !r.fail
	}
	ssMiscSpawnFlags = func(argv, env []string, cwd string, flags uint32, out *os.File) (int, error) {
		r.spawns = append(r.spawns, ssMiscCall{argv: argv, env: env, cwd: cwd, flags: flags, out: out != nil})
		if r.fail {
			return 0, errors.New("spawn refused")
		}
		return 4242, nil
	}
	ssMiscWhich = func(_ *ssCtx, name string) bool { return r.which[name] }
	ssMiscSearchExe = func(_ *ssCtx, name string) (string, bool) { return `C:\fake\` + name + ".exe", true }
	ssMiscOwnerIsGone = func(pid int64) bool { return r.gone[pid] }
	return r
}

func (r *ssMiscRig) write(path, body string, age time.Duration) string {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
		r.t.Fatal(err)
	}
	if age > 0 {
		ts := time.Now().Add(-age)
		if err := os.Chtimes(path, ts, ts); err != nil {
			r.t.Fatal(err)
		}
	}
	return path
}

func (r *ssMiscRig) read(path string) string {
	r.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		r.t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func (r *ssMiscRig) json(path string) pyObj {
	r.t.Helper()
	f := ptQReadJSON(path, false)
	o, ok := f.v.(pyObj)
	if f.state != ptQFileOK || !ok {
		r.t.Fatalf("%s: not a JSON object (state %v)", path, f.state)
	}
	return o
}

func (r *ssMiscRig) run(fn func(*ssCtx)) string {
	r.t.Helper()
	return ssQTry(func() { fn(r.c) })
}

func ssMiscGone(p string) bool { _, err := os.Lstat(p); return err != nil }

func ssMiscEnvHas(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}

// ---- tmp_cleanup / prune / data_migration ------------------------------------------------

func TestSsEHMiscTmpCleanup(t *testing.T) {
	r := newSSMiscRig(t)
	oldS := r.write(filepath.Join(r.b.claude, ".settings-a.json"), "{}", 2*time.Hour)
	newS := r.write(filepath.Join(r.b.claude, ".settings-b.json"), "{}", 0)
	oldC := r.write(filepath.Join(r.b.ckDir, ".checkpoint-x.md"), "x", 2*time.Hour)
	keep := r.write(filepath.Join(r.b.ckDir, "checkpoint-y.md"), "y", 2*time.Hour)
	if why := r.run(ssEHTmpCleanup); why != "" {
		t.Fatal(why)
	}
	if !ssMiscGone(oldS) || ssMiscGone(newS) || !ssMiscGone(oldC) || ssMiscGone(keep) {
		t.Fatalf("cleanup: old settings gone=%v new gone=%v old ckpt gone=%v keep gone=%v",
			ssMiscGone(oldS), ssMiscGone(newS), ssMiscGone(oldC), ssMiscGone(keep))
	}
}

func TestSsEHMiscPrune(t *testing.T) {
	r := newSSMiscRig(t)
	var caches []string
	for i := range 13 {
		age := time.Duration(8*24+i) * time.Hour // all past 7 days, i=0 newest
		if i == 11 {
			age = time.Hour // young: survives even outside the newest 10
		}
		caches = append(caches, r.write(filepath.Join(r.b.cacheDir, "quality-cache-"+string(rune('a'+i))+".json"), "{}", age))
	}
	dec := filepath.Join(r.b.snap, "read-cache", "decisions")
	oldD := r.write(filepath.Join(dec, "a.jsonl"), "", 8*24*time.Hour)
	newD := r.write(filepath.Join(dec, "b.jsonl"), "", time.Hour)
	if why := r.run(ssEHPrune); why != "" {
		t.Fatal(why)
	}
	// newest 10 by mtime: i=11 (1 h) and i=0..8; i=9, 10, 12 are old and outside.
	for i, p := range caches {
		want := i == 9 || i == 10 || i == 12
		if ssMiscGone(p) != want {
			t.Errorf("cache %d gone=%v want %v", i, ssMiscGone(p), want)
		}
	}
	if !ssMiscGone(oldD) || ssMiscGone(newD) {
		t.Fatalf("decisions: old gone=%v new gone=%v", ssMiscGone(oldD), ssMiscGone(newD))
	}
}

func TestSsEHMiscDataMigration(t *testing.T) {
	r := newSSMiscRig(t)
	target := filepath.Join(r.b.claude, "plugins", "data", "token-optimizer-mkt")
	if err := os.MkdirAll(target, 0o777); err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(r.b.claude, "_backups", "token-optimizer", "trends.db"), "legacy-db", 0)
	r.write(filepath.Join(r.b.snap, "kept.json"), "new", 0)
	r.write(filepath.Join(r.b.claude, "_backups", "token-optimizer", "kept.json"), "old", 0)
	r.write(filepath.Join(r.b.cacheDir, "config.json"), `{"a": 1}`, 0)
	if why := r.run(ssEHDataMigration); why != "" {
		t.Fatal(why)
	}
	if got := r.read(filepath.Join(r.b.snap, "trends.db")); got != "legacy-db" {
		t.Fatalf("trends.db = %q", got)
	}
	if got := r.read(filepath.Join(r.b.snap, "kept.json")); got != "new" {
		t.Fatalf("existing file overwritten: %q", got)
	}
	if got := r.read(filepath.Join(r.b.snap, "config", "config.json")); got != `{"a": 1}` {
		t.Fatalf("config.json = %q", got)
	}
	if ssMiscGone(filepath.Join(target, ".migrated")) {
		t.Fatal("no .migrated marker")
	}
	// Marked: a second run copies nothing.
	r.write(filepath.Join(r.b.claude, "_backups", "token-optimizer", "late.txt"), "x", 0)
	r.run(ssEHDataMigration)
	if !ssMiscGone(filepath.Join(r.b.snap, "late.txt")) {
		t.Fatal("migration ran twice")
	}
}

// ---- welcome / nudge ---------------------------------------------------------------------

func TestSsEHMiscWinWelcomeOnce(t *testing.T) {
	r := newSSMiscRig(t)
	if why := r.run(ssEHWinWelcome); why != "" {
		t.Fatal(why)
	}
	got := r.c.err.String()
	if !strings.HasPrefix(got, "  [Token Optimizer v5.2.0] Windows support is now live.\n") ||
		!strings.Contains(got, `measure.py" health-selfcheck`) {
		t.Fatalf("stderr %q", got)
	}
	if v := r.c.readConfigFlag("v52_windows_welcome_shown", false); v != true {
		t.Fatalf("flag %v", v)
	}
	r.c.err.Reset()
	r.run(ssEHWinWelcome)
	if r.c.err.Len() != 0 {
		t.Fatal("shown twice")
	}
}

func TestSsEHMiscV5Welcome(t *testing.T) {
	r := newSSMiscRig(t)
	r.c.lean = true
	r.run(ssEHV5Welcome)
	if r.c.err.Len() != 0 || r.c.readConfigFlag("v5_welcome_shown", false) != false {
		t.Fatal("lean profile showed the welcome")
	}
	r.c.lean = false
	if why := r.run(ssEHV5Welcome); why != "" {
		t.Fatal(why)
	}
	got := r.c.err.String()
	for _, want := range []string{"  Token Optimizer v5: Active Compression\n", "  [ON] Quality Nudges (recommended)\n",
		"  [OFF] Structure Map Measurement (recommended)\n", "No data is transmitted externally."} {
		if !strings.Contains(got, want) {
			t.Fatalf("welcome lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Keep") {
		t.Fatal("keep-warm feature listed on Windows")
	}
	if r.c.readConfigFlag("v5_welcome_shown", false) != true {
		t.Fatal("flag not written")
	}
	if r.c.out.Len() != 0 {
		t.Fatal("welcome reached stdout")
	}
}

func TestSsEHMiscAutoupdateNudge(t *testing.T) {
	r := newSSMiscRig(t)
	r.run(ssEHAutoupdateNudge) // plan.root is not a plugin cache
	if r.c.out.Len() != 0 {
		t.Fatal("nudge outside the plugin cache")
	}
	root := filepath.Join(r.b.claude, "plugins", "cache", "mkt", "token-optimizer", "1.0.0")
	r.write(filepath.Join(root, "skills", "token-optimizer", "scripts", "measure.py"), "", 0)
	r.c.plan.root = root
	if why := r.run(ssEHAutoupdateNudge); why != "" {
		t.Fatal(why)
	}
	want := `{"systemMessage": "  [Token Optimizer] First-run tip: enable auto-update for this marketplace\n` +
		`  so you get bug fixes automatically. In Claude Code:\n\n` +
		`      /plugin  ->  Marketplaces  ->  alexgreensh-token-optimizer\n` +
		`               ->  Enable auto-update"}` + "\n"
	if got := r.c.out.String(); got != want {
		t.Fatalf("stdout\n got %q\nwant %q", got, want)
	}
	r.c.out.Reset()
	r.run(ssEHAutoupdateNudge)
	if r.c.out.Len() != 0 {
		t.Fatal("nudge shown twice")
	}
}

func TestSsEHMiscAutoupdateNudgeQualityBarOff(t *testing.T) {
	r := newSSMiscRig(t)
	root := filepath.Join(r.b.claude, "plugins", "cache", "mkt", "token-optimizer", "1.0.0")
	r.write(filepath.Join(root, "skills", "token-optimizer", "scripts", "measure.py"), "", 0)
	r.c.plan.root = root
	r.c.writeConfigFlag("quality_bar_disabled", true)
	r.run(ssEHAutoupdateNudge)
	if r.c.out.Len() != 0 || r.c.readConfigFlag("autoupdate_nudge_shown", false) != false {
		t.Fatal("nudge despite quality_bar_disabled")
	}
}

// ---- subagent_cache ----------------------------------------------------------------------

func (r *ssMiscRig) settings(body string) {
	r.write(filepath.Join(r.b.claude, "settings.json"), body, 0)
}

func TestSsEHMiscSubagentPendingSpawnsScan(t *testing.T) {
	r := newSSMiscRig(t)
	r.settings(`{"model": "x"}`)
	if why := r.run(ssEHSubagentCache); why != "" {
		t.Fatal(why)
	}
	if len(r.spawns) != 1 {
		t.Fatalf("spawns %d", len(r.spawns))
	}
	s := r.spawns[0]
	if n := len(s.argv); n != 4 || s.argv[2] != "subagent-cache" || s.argv[3] != "scan" ||
		!strings.HasSuffix(s.argv[1], "measure.py") {
		t.Fatalf("argv %q", s.argv)
	}
	lock := r.read(filepath.Join(r.b.snap, ssSCScanLockName))
	if !ssMiscEnvHas(s.env, ssSCScanToken+"="+lock) || !ssMiscEnvHas(s.env, "TOKEN_OPTIMIZER_RUNTIME=claude") ||
		ssMiscEnvHas(s.env, "TOKEN_OPTIMIZER_HOOK=1") {
		t.Fatalf("child env %q (lock %q)", s.env, lock)
	}
	m := r.json(filepath.Join(r.b.snap, ssSCMarkerName))
	ad, _ := pyObjGet(m, "auto_decision")
	d, _ := pyObjGet(ad.(pyObj), "decision")
	if d != "pending" || len(m) != 1 {
		t.Fatalf("marker %s", pyDumps(m, true, false))
	}
	if r.c.out.Len() != 0 {
		t.Fatal("advise-only path printed")
	}
	// The held lock stops a second spawn; the pending decision is not rewritten.
	before := r.read(filepath.Join(r.b.snap, ssSCMarkerName))
	r.run(ssEHSubagentCache)
	if len(r.spawns) != 1 || r.read(filepath.Join(r.b.snap, ssSCMarkerName)) != before {
		t.Fatal("second session spawned again or rewrote the marker")
	}
}

func TestSsEHMiscSubagentFreshVerdictJudged(t *testing.T) {
	r := newSSMiscRig(t)
	r.settings(`{}`)
	r.write(filepath.Join(r.b.snap, ssSCVerdictName), `{"version": 1, "ts": `+pyFloatStr(ssMiscNowS()-60)+
		`, "complete": true, "since_ts": null, "window_days": 30, "payoff": {"subagent_requests": 250, "window_days": 30, `+
		`"savings_usd_est": 2.5, "extra_write_cost_usd_est": 1.0, "missed_read_tokens": 1000, "realized_read_tokens": 5}, "reason": null}`, 0)
	if why := r.run(ssEHSubagentCache); why != "" {
		t.Fatal(why)
	}
	if len(r.spawns) != 0 {
		t.Fatal("fresh verdict still spawned a scan")
	}
	m := r.json(filepath.Join(r.b.snap, ssSCMarkerName))
	adv, _ := pyObjGet(m, "auto_decision")
	ad := adv.(pyObj)
	var keys []string
	for _, kv := range ad {
		keys = append(keys, kv.k)
	}
	if got := strings.Join(keys, ","); got != "decision,tokens,days,reason,verdict_ts,ts" {
		t.Fatalf("auto_decision keys %s", got)
	}
	if d, _ := pyObjGet(ad, "decision"); d != "recommend" {
		t.Fatalf("decision %v", d)
	}
	if rs, _ := pyObjGet(ad, "reason"); rs != "pays: saved $2.50 vs premium $1.00" {
		t.Fatalf("reason %v", rs)
	}
}

func TestSsEHMiscSubagentJudgeNotEnoughData(t *testing.T) {
	d := ssSCJudge(pyObj{{"subagent_requests", int64(12)}, {"window_days", int64(7)}})
	if got := pyDumps(d, true, false); got != `{"decision": "not-enough-data", "reason": "not enough data: 12 subagent requests in the last 7 days, need 200"}` {
		t.Fatal(got)
	}
	d = ssSCJudge(pyObj{{"subagent_requests", int64(300)}, {"savings_usd_est", 1.0}, {"extra_write_cost_usd_est", 1.0}})
	if got := pyDumps(d, true, false); got != `{"decision": "would-not-pay", "reason": "would not pay: saved $1.00 vs premium $1.00"}` {
		t.Fatal(got)
	}
}

func TestSsEHMiscSubagentUserSetKey(t *testing.T) {
	r := newSSMiscRig(t)
	r.settings(`{"subagentPromptCacheTtl": "5m"}`)
	if why := r.run(ssEHSubagentCache); why != "" {
		t.Fatal(why)
	}
	m := r.json(filepath.Join(r.b.snap, ssSCMarkerName))
	if st, _ := pyObjGet(m, "state"); st != "user-set" || len(r.spawns) != 0 {
		t.Fatalf("marker %s spawns %d", pyDumps(m, true, false), len(r.spawns))
	}
}

func TestSsEHMiscSubagentOneHourInPlaceAlwaysScans(t *testing.T) {
	r := newSSMiscRig(t)
	r.settings(`{"subagentPromptCacheTtl": "1h"}`)
	r.write(filepath.Join(r.b.snap, ssSCMarkerName), `{"state": "set", "set_ts": 1700000000.5, "set_by": "token-optimizer"}`, 0)
	if why := r.run(ssEHSubagentCache); why != "" {
		t.Fatal(why)
	}
	if len(r.spawns) != 1 || strings.Join(r.spawns[0].argv[2:], " ") != "subagent-cache scan --since 1700000000.5" {
		t.Fatalf("spawns %+v", r.spawns)
	}
}

func TestSsEHMiscSubagentDeclined(t *testing.T) {
	r := newSSMiscRig(t)
	r.settings(`{}`)
	r.write(filepath.Join(r.b.snap, ssSCMarkerName), `{"state": "set", "set_ts": 1.0}`, 0)
	r.run(ssEHSubagentCache)
	m := r.json(filepath.Join(r.b.snap, ssSCMarkerName))
	if st, _ := pyObjGet(m, "state"); st != "user-declined" {
		t.Fatalf("marker %s", pyDumps(m, true, false))
	}
	if p, _ := pyObjGet(m, "declined_previous"); p != "(absent)" {
		t.Fatalf("declined_previous %v", p)
	}
	// Sticky from now on.
	before := r.read(filepath.Join(r.b.snap, ssSCMarkerName))
	r.run(ssEHSubagentCache)
	if r.read(filepath.Join(r.b.snap, ssSCMarkerName)) != before || len(r.spawns) != 0 {
		t.Fatal("sticky state touched")
	}
}

func TestSsEHMiscSubagentGuards(t *testing.T) {
	r := newSSMiscRig(t)
	// No settings.json: unknown settings, nothing is written.
	r.run(ssEHSubagentCache)
	if !ssMiscGone(filepath.Join(r.b.snap, ssSCMarkerName)) || len(r.spawns) != 0 {
		t.Fatal("missing settings.json still recorded a decision")
	}
	// A project settings file that sets the key outranks the user file.
	r.settings(`{}`)
	r.write(filepath.Join(r.c.env.cwd, ".claude", "settings.local.json"), `{"subagentPromptCacheTtl": "1h"}`, 0)
	r.run(ssEHSubagentCache)
	if !ssMiscGone(filepath.Join(r.b.snap, ssSCMarkerName)) {
		t.Fatal("external holder ignored")
	}
	// The env overrides stand down too.
	os.Remove(filepath.Join(r.c.env.cwd, ".claude", "settings.local.json"))
	r.env["FORCE_PROMPT_CACHING_5M"] = "1"
	r.run(ssEHSubagentCache)
	if !ssMiscGone(filepath.Join(r.b.snap, ssSCMarkerName)) {
		t.Fatal("env override ignored")
	}
	delete(r.env, "FORCE_PROMPT_CACHING_5M")
	r.env[ssSCEnv] = " Yes "
	if why := r.run(ssEHSubagentCache); why != "subagent_cache_force_on" {
		t.Fatalf("force-on: %q", why)
	}
	r.env[ssSCEnv] = "off"
	if why := r.run(ssEHSubagentCache); why != "" {
		t.Fatalf("opt-out without a TO marker: %q", why)
	}
	r.write(filepath.Join(r.b.snap, ssSCMarkerName), `{"state": "set", "set_ts": 1.0}`, 0)
	if why := r.run(ssEHSubagentCache); why != "subagent_cache_optout_undo" {
		t.Fatalf("opt-out undo: %q", why)
	}
}

// ---- recs_fresh --------------------------------------------------------------------------

func TestSsEHMiscRecsFresh(t *testing.T) {
	r := newSSMiscRig(t)
	rec := filepath.Join(r.b.snap, ssRecsRecordName)
	r.write(rec, `{"schema": 1, "items": [], "measured_ts": `+pyFloatStr(ssMiscNowS()-60)+`}`, 0)
	r.run(ssEHRecsFresh)
	if len(r.spawns) != 0 {
		t.Fatal("fresh record refreshed")
	}
	r.write(rec, `{"schema": 1, "items": [], "provisional": true, "measured_ts": `+pyFloatStr(ssMiscNowS()-400)+`}`, 0)
	if why := r.run(ssEHRecsFresh); why != "" {
		t.Fatal(why)
	}
	if len(r.spawns) != 1 || strings.Join(r.spawns[0].argv[2:], " ") != "recommendations refresh" {
		t.Fatalf("spawns %+v", r.spawns)
	}
	lock := filepath.Join(r.b.snap, ssRecsLockName)
	if !ssMiscEnvHas(r.spawns[0].env, ssRecsToken+"="+r.read(lock)) {
		t.Fatal("token not handed to the child")
	}
	// Held lock: no second spawn. Stale lock: reclaimed.
	r.run(ssEHRecsFresh)
	if len(r.spawns) != 1 {
		t.Fatal("spawned under a held lock")
	}
	old := time.Now().Add(-10 * time.Minute)
	os.Chtimes(lock, old, old)
	r.run(ssEHRecsFresh)
	if len(r.spawns) != 2 {
		t.Fatal("stale lock not reclaimed")
	}
}

func TestSsEHMiscRecsSpawnFailureFreesLock(t *testing.T) {
	r := newSSMiscRig(t)
	r.fail = true
	r.run(ssEHRecsFresh)
	if !ssMiscGone(filepath.Join(r.b.snap, ssRecsLockName)) {
		t.Fatal("lock kept after a failed spawn")
	}
	if log := r.read(filepath.Join(r.b.snap, "logs", "spawn-failures.log")); !strings.Contains(log, "usage recommendations refresh spawn failed") {
		t.Fatalf("log %q", log)
	}
	r.env["PYTEST_CURRENT_TEST"] = "x"
	n := len(r.spawns)
	r.run(ssEHRecsFresh)
	if len(r.spawns) != n {
		t.Fatal("PYTEST_CURRENT_TEST did not stand down")
	}
}

// ---- dashboard_stale ---------------------------------------------------------------------

func TestSsEHMiscDashboardFreshAndStale(t *testing.T) {
	r := newSSMiscRig(t)
	r.run(ssEHDashboardStale) // no dashboard.html
	if len(r.spawns) != 0 || r.c.err.Len() != 0 {
		t.Fatal("acted without a dashboard")
	}
	html := r.write(filepath.Join(r.b.snap, "dashboard.html"), "<html>", 0)
	meta := r.write(filepath.Join(r.b.snap, "dashboard.meta.json"), `{"version": "0.0.0", "shape": "`+ssDashShape+`"}`, 0)
	r.run(ssEHDashboardStale)
	if len(r.spawns) != 0 {
		t.Fatal("fresh sidecar regenerated")
	}
	r.write(meta, `{"version": "99.0.0", "shape": "old"}`, 0) // a newer build wrote it
	r.run(ssEHDashboardStale)
	if len(r.spawns) != 0 {
		t.Fatal("clobbered a newer build's dashboard")
	}
	os.Remove(meta)
	r.write(html, `x "version": "0.0.0" y `+ssDashShape, 0) // legacy HTML scan: fresh
	r.run(ssEHDashboardStale)
	if len(r.spawns) != 0 {
		t.Fatal("fresh legacy dashboard regenerated")
	}
	r.write(meta, `{"version": "0.0.0", "shape": "old"}`, 0)
	if why := r.run(ssEHDashboardStale); why != "" {
		t.Fatal(why)
	}
	if len(r.spawns) != 1 {
		t.Fatalf("spawns %d", len(r.spawns))
	}
	s := r.spawns[0]
	if strings.Join(s.argv[2:], " ") != "dashboard --quiet --days 30 --force" || s.argv[0] != "python" ||
		s.flags != uint32(ptQDetachedProcess|ptQCreateNoWindow) {
		t.Fatalf("spawn %+v", s)
	}
	if !ssMiscEnvHas(s.env, "TOKEN_OPTIMIZER_INTERACTIVE=1") || !ssMiscEnvHas(s.env, "TOKEN_OPTIMIZER_DASHBOARD_SELFHEAL=1") ||
		ssMiscEnvHas(s.env, "TOKEN_OPTIMIZER_HOOK=1") {
		t.Fatalf("env %q", s.env)
	}
	if got := r.read(filepath.Join(r.b.snap, ssDashHealLock)); got != "4242" {
		t.Fatalf("launch marker %q", got)
	}
	if got := r.c.err.String(); got != "  [Token Optimizer] Refreshing dashboard to v0.0.0 (background)\n" {
		t.Fatalf("stderr %q", got)
	}
	// The fresh launch marker collapses a second session's spawn; the line still prints.
	r.c.err.Reset()
	r.run(ssEHDashboardStale)
	if len(r.spawns) != 1 || !strings.Contains(r.c.err.String(), "Refreshing dashboard") {
		t.Fatal("second session spawned again")
	}
}

func TestSsEHMiscDashboardHistoryWindow(t *testing.T) {
	r := newSSMiscRig(t)
	hist := r.write(filepath.Join(r.b.cacheDir, "dashboard-history.json"), `{"days": 7}`, 0)
	if d := ssDashSelectedDays(r.c); d != 7 {
		t.Fatalf("days %d", d)
	}
	r.write(hist, `{"days": "all"}`, 0)
	if why := r.run(func(c *ssCtx) { ssDashSelectedDays(c) }); !strings.Contains(why, "'all'") {
		t.Fatalf("why %q", why)
	}
	r.write(hist, `{"days": 0}`, 0)
	if d := ssDashSelectedDays(r.c); d != 30 {
		t.Fatalf("days %d", d)
	}
}

func TestSsEHMiscDashboardBackoff(t *testing.T) {
	r := newSSMiscRig(t)
	r.write(filepath.Join(r.b.snap, "dashboard.html"), "<html>", 0)
	r.write(filepath.Join(r.b.snap, ssDashBackoffName), "", 0)
	r.run(ssEHDashboardStale)
	if len(r.spawns) != 0 {
		t.Fatal("spawned during the backoff")
	}
	if !strings.Contains(r.c.err.String(), "Refreshing dashboard") {
		t.Fatal("the refresh line is printed regardless of the claim")
	}
}

func TestSsEHMiscDashboardSpawnFailure(t *testing.T) {
	r := newSSMiscRig(t)
	r.fail = true
	r.write(filepath.Join(r.b.snap, "dashboard.html"), "<html>", 0)
	r.run(ssEHDashboardStale)
	if !ssMiscGone(filepath.Join(r.b.snap, ssDashHealLock)) {
		t.Fatal("own launch marker kept after a failed spawn")
	}
	if log := r.read(filepath.Join(r.b.snap, "logs", "spawn-failures.log")); !strings.Contains(log, "dashboard self-heal spawn failed: OSError: spawn refused") {
		t.Fatalf("log %q", log)
	}
}

func TestSsEHMiscParseSemver(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want [3]int64
		ok   bool
	}{
		{"v5.4.9-rc1+b2", [3]int64{5, 4, 9}, true},
		{"6", [3]int64{6, 0, 0}, true},
		{"x.1", [3]int64{}, false},
		{nil, [3]int64{}, false},
		{1.5, [3]int64{1, 5, 0}, true},
	} {
		got, ok := ssParseSemver(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%v: %v %v", tc.in, got, ok)
		}
	}
}

// ---- sweep_leases ------------------------------------------------------------------------

func TestSsEHMiscSweepLeases(t *testing.T) {
	r := newSSMiscRig(t)
	cd := r.b.cacheDir
	expired := r.write(filepath.Join(cd, "a.qlease"), `{"expires_wall": `+pyFloatStr(ssMiscNowS()-7200)+`}`, 0)
	live := r.write(filepath.Join(cd, "b.qlease"), `{"expires_wall": `+pyFloatStr(ssMiscNowS()+10)+`}`, 0)
	corruptOld := r.write(filepath.Join(cd, "c.qlease"), `{"expires`, 2*24*time.Hour)
	corruptNew := r.write(filepath.Join(cd, "d.qlease"), `{"expires`, 0)
	qlock := r.write(filepath.Join(cd, "x.qlock"), "", 2*24*time.Hour)
	cand := r.write(filepath.Join(cd, ".x.candidate-1"), "", 2*24*time.Hour)
	other := r.write(filepath.Join(cd, "keep.txt"), "", 2*24*time.Hour)
	hex32 := strings.Repeat("ab", 16)
	orphan := r.write(filepath.Join(r.b.snap, "..archive-cleanup.lease.candidate-"+hex32), `{"pid": 77}`, 2*24*time.Hour)
	owned := r.write(filepath.Join(r.b.snap, "..cohort_tripwire.lock.lease.candidate-"+hex32), `{"pid": 88}`, 2*24*time.Hour)
	young := r.write(filepath.Join(r.b.snap, "..archive-cleanup.lease.candidate-"+strings.Repeat("cd", 16)), `{"pid": 0}`, 0)
	r.gone[77] = true
	if why := r.run(ssEHSweepLeases); why != "" {
		t.Fatal(why)
	}
	for p, wantGone := range map[string]bool{expired: true, live: false, corruptOld: true, corruptNew: false,
		qlock: true, cand: true, other: false, orphan: true, owned: false, young: false} {
		if ssMiscGone(p) != wantGone {
			t.Errorf("%s gone=%v want %v", filepath.Base(p), ssMiscGone(p), wantGone)
		}
	}
	if ssMiscGone(filepath.Join(cd, ssSweepMarkerName)) {
		t.Fatal("throttle marker not stamped")
	}
	// Throttled for a day.
	again := r.write(filepath.Join(cd, "e.qlock"), "", 2*24*time.Hour)
	r.run(ssEHSweepLeases)
	if ssMiscGone(again) {
		t.Fatal("swept inside the throttle window")
	}
}

func TestSsEHMiscSweepQleaseNotADict(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.qlease")
	if err := os.WriteFile(p, []byte(`[1]`), 0o666); err != nil {
		t.Fatal(err)
	}
	if n := ssSweepStaleLeases(dir, ssMiscNowS()); n != 0 || ssMiscGone(p) {
		t.Fatal("a list qlease must abort the scan (AttributeError)")
	}
}

func TestSsEHMiscCandidatePid(t *testing.T) {
	dir := t.TempDir()
	for body, want := range map[string]int64{`{"pid": 12}`: 12, `{"pid": "13"}`: 13, `{"pid": 14.9}`: 14,
		`{"pid": true}`: 1, `{"pid": null}`: 0, `[1]`: 0, "\xff\xfe": 0, `{}`: 0} {
		p := filepath.Join(dir, "c")
		if err := os.WriteFile(p, []byte(body), 0o666); err != nil {
			t.Fatal(err)
		}
		if got, ok := ssSweepCandidatePid(p); !ok || got != want {
			t.Errorf("%q: %d %v", body, got, ok)
		}
	}
}

// ---- baseline ----------------------------------------------------------------------------

func TestSsEHMiscBaseline(t *testing.T) {
	r := newSSMiscRig(t)
	if why := r.run(ssEHBaseline); why != "structural_ledger_tick_due" {
		t.Fatalf("no history: %q", why)
	}
	hist := filepath.Join(r.b.snap, "prefix_history.jsonl")
	recent := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05") + "+00:00"
	r.write(hist, `{"ts": "2020-01-01T00:00:00+00:00"}`+"\r\n"+`{"ts": "`+recent+`"}`+"\n\n", 0)
	if why := r.run(ssEHBaseline); why != "structural_ledger_tick_due" {
		t.Fatalf("no structural baseline: %q", why)
	}
	r.write(filepath.Join(r.b.snap, "structural_baseline.json"), "{}", 0)
	if why := r.run(ssEHBaseline); why != "pristine_baseline_capture" {
		t.Fatalf("no snapshot_before: %q", why)
	}
	r.write(filepath.Join(r.b.snap, "snapshot_before.json"), "{}", 0)
	if why := r.run(ssEHBaseline); why != "" {
		t.Fatalf("steady state: %q", why)
	}
	r.write(hist, `{"ts": "2020-01-01T00:00:00Z"}`, 0)
	if why := r.run(ssEHBaseline); why != "structural_ledger_tick_due" {
		t.Fatalf("six hours passed: %q", why)
	}
	r.write(hist, `[1]`, 0) // rows[-1].get raises: session_start_tick answers None
	if why := r.run(ssEHBaseline); why != "" {
		t.Fatalf("broken last row: %q", why)
	}
}

func TestSsEHMiscStructuralToEpoch(t *testing.T) {
	for _, tc := range []struct {
		in       any
		want     float64
		has, why bool
	}{
		{"2024-01-02T03:04:05+00:00", 1704164645, true, false},
		{"2024-01-02 03:04:05.5", 1704164645.5, true, false},
		{"2024-01-02T05:04:05+02:00", 1704164645, true, false},
		{"2024-02-30T00:00:00", 0, false, false},
		{"0000-01-01T00:00:00", 0, false, false},
		{"2024-01-01T00:00:00+24:00", 0, false, false},
		{nil, 0, false, false},
		{int64(42), 42, true, false},
		{[]any{}, 0, false, false},
		{"yesterday", 0, false, true},
	} {
		var got float64
		var has bool
		why := ssQTry(func() { got, has, _ = ssStructuralToEpoch(tc.in) })
		if (why != "") != tc.why || got != tc.want || has != tc.has {
			t.Errorf("%v: %v %v %q", tc.in, got, has, why)
		}
	}
}

// ---- vscode ------------------------------------------------------------------------------

func TestSsEHMiscVSCode(t *testing.T) {
	r := newSSMiscRig(t)
	r.which["code"] = true
	if why := r.run(ssEHVSCode); why != "" {
		t.Fatalf("plain terminal: %q", why)
	}
	r.env["TERM_PROGRAM"] = "vscode"
	if why := r.run(ssEHVSCode); why != "vscode_ext_check_due" {
		t.Fatalf("due: %q", why)
	}
	r.c.writeConfigFlag("vscode_ext_last_check", ssMiscNowS()-60)
	if why := r.run(ssEHVSCode); why != "" {
		t.Fatalf("throttled: %q", why)
	}
	r.c.writeConfigFlag("vscode_ext_last_check", ssMiscNowS()-90000)
	r.which["code"] = false
	if why := r.run(ssEHVSCode); why != "" {
		t.Fatalf("no CLI: %q", why)
	}
	delete(r.env, "TERM_PROGRAM")
	r.c.plan.env = append(r.c.plan.env, "vscode_pid=1") // os.environ keys are upper case on Windows
	r.which["cursor"] = true
	if why := r.run(ssEHVSCode); why != "vscode_ext_check_due" {
		t.Fatalf("VSCODE_ marker: %q", why)
	}
	r.c.writeConfigFlag("vscode_ext_disabled", true)
	if why := r.run(ssEHVSCode); why != "" {
		t.Fatalf("opted out: %q", why)
	}
}

// ---- update_check ------------------------------------------------------------------------

func TestSsEHMiscUpdateCheck(t *testing.T) {
	r := newSSMiscRig(t)
	inst := r.b.cacheDir // RUNTIME_DIR/token-optimizer
	r.run(ssEHUpdateCheck)
	if len(r.spawns) != 0 {
		t.Fatal("spawned without a script install")
	}
	if err := os.MkdirAll(filepath.Join(inst, ".git"), 0o777); err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(inst, "install.sh"), "", 0)
	r.write(filepath.Join(inst, ".last-update-check"), "", 2*time.Hour)
	r.run(ssEHUpdateCheck)
	if len(r.spawns) != 0 {
		t.Fatal("checked twice in a day")
	}
	r.write(filepath.Join(inst, ".last-update-check"), "", 25*time.Hour)
	if why := r.run(ssEHUpdateCheck); why != "" {
		t.Fatal(why)
	}
	if len(r.spawns) != 1 {
		t.Fatalf("spawns %d", len(r.spawns))
	}
	s := r.spawns[0]
	if s.argv[0] != `C:\fake\bash.exe` || s.argv[1] != filepath.Join(inst, "install.sh") || s.cwd != inst || !s.out ||
		s.flags != uint32(ptQDetachedProcess|ptQNewProcessGroup|ptQBreakawayFromJob|ptQCreateNoWindow) {
		t.Fatalf("spawn %+v", s)
	}
	st, err := os.Stat(filepath.Join(inst, ".last-update-check"))
	if err != nil || time.Since(st.ModTime()) > time.Minute {
		t.Fatal("marker not refreshed")
	}
	if ssMiscGone(filepath.Join(inst, ".last-update.log")) {
		t.Fatal("no update log")
	}
	r.c.lean = true
	r.write(filepath.Join(inst, ".last-update-check"), "", 25*time.Hour)
	r.run(ssEHUpdateCheck)
	if len(r.spawns) != 1 {
		t.Fatal("lean profile spawned the installer")
	}
}

// ---- helpers -----------------------------------------------------------------------------

func TestSsEHMiscPyEq(t *testing.T) {
	for _, tc := range []struct {
		a, b any
		want bool
	}{
		{"x", "x", true}, {"1", int64(1), false}, {true, int64(1), true}, {int64(2), 2.0, true},
		{nil, nil, true}, {nil, int64(0), false}, {[]any{}, int64(1), false}, {pyObj{}, "x", false},
	} {
		if got := ssPyEq(tc.a, tc.b); got != tc.want {
			t.Errorf("%v == %v: %v", tc.a, tc.b, got)
		}
	}
	if why := ssQTry(func() { ssPyEq([]any{}, []any{}) }); why == "" {
		t.Fatal("two containers must hand off")
	}
}

func TestSsEHMiscRegistered(t *testing.T) {
	for _, k := range []string{"subagent_cache", "recs_fresh", "baseline", "dashboard_stale", "sweep_leases", "vscode",
		"win_welcome", "v5_welcome", "data_migration", "tmp_cleanup", "prune", "update_check", "autoupdate_nudge"} {
		if ssEHBlocks[k] == nil {
			t.Errorf("%s not registered", k)
		}
	}
}
