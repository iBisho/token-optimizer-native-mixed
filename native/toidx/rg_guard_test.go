package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// rgFixture is a snapshot dir with one session's archive and a plugin root.
type rgFixture struct {
	t        *testing.T
	snap     string
	sid      string
	archive  string
	manifest []string
}

func newRgFixture(t *testing.T) *rgFixture {
	t.Helper()
	home := t.TempDir()
	plugin := filepath.Join(home, "plugin")
	scripts := filepath.Join(plugin, "skills", "token-optimizer", "scripts")
	if err := os.MkdirAll(scripts, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scripts, "measure.py"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "TOKEN_OPTIMIZER") || strings.HasPrefix(k, "CLAUDE") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	snap := filepath.Join(home, "snap")
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	oldRoot := ptPluginRoot
	ptPluginRoot = plugin
	t.Cleanup(func() { ptPluginRoot = oldRoot; ptWhy = "" })
	ptWhy = ""
	f := &rgFixture{t: t, snap: snap, sid: "sess-1"}
	f.archive = filepath.Join(snap, "tool-archive", f.sid)
	if err := os.MkdirAll(f.archive, 0o777); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *rgFixture) entry(tool string, input any, id, ts string, tokens int) {
	fp := ptToolFingerprint(tool, input)
	line := pyDumps(pyObj{{"tool_name", tool}, {"tool_use_id", id}, {"args_hash", fp}, {"tokens_est", tokens}, {"timestamp", ts}}, true, false)
	f.manifest = append(f.manifest, line)
}

func (f *rgFixture) writeManifest() {
	f.t.Helper()
	data := strings.Join(f.manifest, "\r\n") + "\r\n"
	if err := os.WriteFile(filepath.Join(f.archive, "manifest.jsonl"), []byte(data), 0o666); err != nil {
		f.t.Fatal(err)
	}
}

func (f *rgFixture) writeEntry(id, response string) {
	f.t.Helper()
	data := pyDumps(pyObj{{"tool_name", "mcp__srv__fetch"}, {"response", response}}, true, false)
	if err := os.WriteFile(filepath.Join(f.archive, id+".json"), []byte(data), 0o666); err != nil {
		f.t.Fatal(err)
	}
}

func rgPayload(tool string, input any, sid string) []byte {
	m := map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": input, "session_id": sid}
	return []byte(pyDumps(m, true, true))
}

func rgRun(t *testing.T, data []byte) (string, bool) {
	t.Helper()
	var out bytes.Buffer
	ok := rgNativeTo(data, time.Now(), &out)
	return out.String(), ok
}

func rgTS(ago time.Duration) string { return rdPyISOUTC(time.Now().Add(-ago)) }

func rgSavingsRows(t *testing.T, snap string) [][]any {
	t.Helper()
	db, ok := pyConnectRO(filepath.Join(snap, "trends.db"), time.Second)
	if !ok {
		return nil
	}
	defer db.close()
	rows, err := db.query("SELECT event_type, tokens_saved, session_id, detail, origin FROM savings_events ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestRgNeutral(t *testing.T) {
	f := newRgFixture(t)
	input := map[string]any{"q": "x"}
	cases := []struct {
		name string
		data []byte
	}{
		{"empty stdin", nil},
		{"empty object", []byte("{}")},
		{"native tool", rgPayload("Read", map[string]any{"file_path": "a"}, f.sid)},
		{"no tool name", []byte(`{"session_id": "sess-1"}`)},
		{"falsy tool name", []byte(`{"tool_name": 0}`)},
		{"live state tool", rgPayload("mcp__claude-in-chrome__navigate", input, f.sid)},
		{"recovery tool", rgPayload("mcp__srv__headroom_retrieve", input, f.sid)},
		{"no manifest", rgPayload("mcp__srv__fetch", input, f.sid)},
		{"no session id", rgPayload("mcp__srv__fetch", input, "")},
		{"blank session id", rgPayload("mcp__srv__fetch", input, "  ")},
		{"invalid session id", rgPayload("mcp__srv__fetch", input, "a/b")},
		{"non-str session id", []byte(`{"tool_name": "mcp__srv__fetch", "session_id": 5}`)},
	}
	for _, c := range cases {
		out, ok := rgRun(t, c.data)
		if !ok || out != rgNeutral+"\n" {
			t.Errorf("%s: ok=%v out=%q", c.name, ok, out)
		}
	}
}

func TestRgHandOff(t *testing.T) {
	newRgFixture(t)
	cases := map[string]string{
		"list payload":      `[1]`,
		"invalid utf-8":     "{\"tool_name\": \"\xff\"}",
		"truthy tool name":  `{"tool_name": [1], "session_id": "s"}`,
		"user live state":   "",
		"huge int":          `{"tool_name": "mcp__a__b", "tool_input": {"n": ` + strings.Repeat("9", 4400) + `}, "session_id": "s"}`,
		"non-object":        `"x"`,
		"bad json":          `{"tool_name": `,
		"debug env":         "",
		"truncated payload": `{"tool_name": "mcp__a__b"`,
	}
	for name, body := range cases {
		switch name {
		case "user live state":
			t.Setenv("TOKEN_OPTIMIZER_LIVE_STATE_TOOLS", "mcp__x__*")
			body = `{"tool_name": "mcp__a__b", "session_id": "s"}`
		case "debug env":
			t.Setenv("TOKEN_OPTIMIZER_DEBUG", "1")
			body = `{}`
		}
		ptWhy = ""
		if out, ok := rgRun(t, []byte(body)); ok {
			t.Errorf("%s: answered natively: %q", name, out)
		}
		if name == "user live state" {
			t.Setenv("TOKEN_OPTIMIZER_LIVE_STATE_TOOLS", "")
		}
		if name == "debug env" {
			t.Setenv("TOKEN_OPTIMIZER_DEBUG", "")
		}
	}
}

func TestRgDeny(t *testing.T) {
	f := newRgFixture(t)
	input := map[string]any{"q": "ünï", "n": json.Number("2")}
	f.entry("mcp__srv__fetch", input, "toolu_old", rgTS(30*time.Second), 111)
	f.entry("mcp__srv__other", input, "toolu_other", rgTS(20*time.Second), 5)
	f.entry("mcp__srv__fetch", input, "toolu_gone", rgTS(10*time.Second), 222) // no archive file: skipped
	f.writeManifest()
	f.writeEntry("toolu_old", "the result")
	out, ok := rgRun(t, rgPayload("mcp__srv__fetch", input, f.sid))
	if !ok {
		t.Fatalf("handed off: %s", ptWhy)
	}
	var got struct {
		H struct {
			Event    string `json:"hookEventName"`
			Decision string `json:"permissionDecision"`
			Reason   string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	if got.H.Event != "PreToolUse" || got.H.Decision != "deny" {
		t.Fatalf("got %q", out)
	}
	if !strings.Contains(out, "\\u2014") || strings.Contains(out, "\xe2\x80\x94") {
		t.Errorf("ensure_ascii expected: %q", out)
	}
	if !strings.HasPrefix(got.H.Reason, "Token Optimizer: this exact mcp__srv__fetch call already ran and its full result is archived on disk (id toolu_old) — re-fetching") {
		t.Errorf("reason %q", got.H.Reason)
	}
	if !strings.Contains(got.H.Reason, "in Bash:\n    python ") || !strings.HasSuffix(got.H.Reason, "measure.py expand toolu_old") {
		t.Errorf("reason tail %q", got.H.Reason)
	}
	rows := rgSavingsRows(t, f.snap)
	if len(rows) != 1 || rows[0][0] != "tool_archive_refetch_block" || rows[0][1] != int64(111) || rows[0][2] != "sess-1" ||
		rows[0][3] != "blocked re-fetch of mcp__srv__fetch (archived toolu_old)" || rows[0][4] != "local" {
		t.Errorf("savings rows %v", rows)
	}
	// a different argument is not a duplicate
	out, ok = rgRun(t, rgPayload("mcp__srv__fetch", map[string]any{"q": "z"}, f.sid))
	if !ok || out != rgNeutral+"\n" {
		t.Errorf("other args: %v %q", ok, out)
	}
}

func TestRgWindowAndReset(t *testing.T) {
	f := newRgFixture(t)
	input := map[string]any{"q": "x"}
	f.entry("mcp__srv__fetch", input, "toolu_a", rgTS(100*time.Second), 0)
	f.writeManifest()
	f.writeEntry("toolu_a", "r")
	payload := rgPayload("mcp__srv__fetch", input, f.sid)
	deny := func(label string, want bool) {
		t.Helper()
		out, ok := rgRun(t, payload)
		if !ok {
			t.Fatalf("%s: handed off: %s", label, ptWhy)
		}
		if got := strings.Contains(out, `"deny"`); got != want {
			t.Errorf("%s: deny=%v want %v: %q", label, got, want, out)
		}
	}
	deny("inside the window", true)
	if rows := rgSavingsRows(t, f.snap); len(rows) != 0 {
		t.Errorf("tokens_est 0 must not log: %v", rows)
	}
	t.Setenv("TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS", "50")
	deny("window 50 s", false)
	t.Setenv("TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS", "0")
	deny("window 0", false)
	t.Setenv("TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS", "bogus")
	deny("window bogus falls back to 300", true)
	t.Setenv("TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS", "")
	marker := filepath.Join(f.archive, "context_reset_at")
	if err := os.WriteFile(marker, []byte(strconvFloat(float64(time.Now().Add(-50*time.Second).UnixNano())/1e9)+"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	deny("reset after the archive", false)
	if err := os.WriteFile(marker, []byte(strconvFloat(float64(time.Now().Add(-500*time.Second).UnixNano())/1e9)), 0o666); err != nil {
		t.Fatal(err)
	}
	deny("reset before the archive", true)
	if err := os.WriteFile(marker, []byte("garbage"), 0o666); err != nil {
		t.Fatal(err)
	}
	deny("garbage marker reads as 0", true)
	if err := os.WriteFile(marker, []byte("nan"), 0o666); err != nil {
		t.Fatal(err)
	}
	ptWhy = ""
	if _, ok := rgRun(t, payload); ok {
		t.Error("a nan marker must hand off")
	}
}

func strconvFloat(f float64) string { return pyFloatStr(f) }

func TestRgManifestShapes(t *testing.T) {
	f := newRgFixture(t)
	input := map[string]any{"q": "x"}
	payload := rgPayload("mcp__srv__fetch", input, f.sid)
	good := func() string {
		fp := ptToolFingerprint("mcp__srv__fetch", input)
		return `{"tool_name": "mcp__srv__fetch", "tool_use_id": "toolu_a", "args_hash": "` + fp + `", "tokens_est": 7, "timestamp": "` + rgTS(5*time.Second) + `"}`
	}
	f.writeEntry("toolu_a", "r")
	write := func(lines ...string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(f.archive, "manifest.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	check := func(label string, wantDeny, wantNative bool) {
		t.Helper()
		ptWhy = ""
		out, ok := rgRun(t, payload)
		if ok != wantNative {
			t.Errorf("%s: native=%v want %v (%s)", label, ok, wantNative, ptWhy)
			return
		}
		if ok && strings.Contains(out, `"deny"`) != wantDeny {
			t.Errorf("%s: %q", label, out)
		}
	}
	write("not json", "", good(), "   ")
	check("junk lines are skipped", true, true)
	write(good(), `[1, 2]`)
	check("a newer non-dict entry ends the lookup", false, true)
	write(good(), `null`)
	check("a newer null entry ends the lookup", false, true)
	write(`{"tool_name": "x"}`, good(), `{"tool_name": "y"}`)
	check("older and newer non-matches are fine", true, true)
	if err := os.WriteFile(filepath.Join(f.archive, "manifest.jsonl"), []byte(good()+"\n\xff\xfe\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	check("invalid UTF-8 allows", false, true)
	write(strings.Replace(good(), `"toolu_a"`, `"toolu a"`, 1))
	check("odd id hands off", false, false)
	write(strings.Replace(good(), `"toolu_a"`, `5`, 1))
	check("non-str id hands off", false, false)
	write(strings.Replace(good(), `"toolu_a"`, `""`, 1))
	check("empty id is skipped", false, true)
	write(strings.Replace(good(), rgTS(5*time.Second), "yesterday", 1))
	check("unparseable-looking text hands off", false, false)
	write(strings.Replace(good(), `"timestamp": "`+rgTS(5*time.Second)+`"`, `"timestamp": null`, 1))
	check("missing timestamp is outside the window", false, true)
	write(strings.Replace(good(), `"tokens_est": 7`, `"tokens_est": "x"`, 1))
	check("tokens_est text hands off", false, false)
	write(strings.Replace(good(), `"tokens_est": 7`, `"tokens_est": [1]`, 1))
	check("tokens_est list raises, so allowed", false, true)
	write(strings.Replace(good(), `"tokens_est": 7`, `"tokens_est": 3.9`, 1))
	check("tokens_est float", true, true)
	// 5000 newest lines only
	lines := []string{good()}
	for i := 0; i < 5000; i++ {
		lines = append(lines, `{"tool_name": "other"}`)
	}
	write(lines...)
	check("a match older than 5000 lines is not seen", false, true)
	// a corrupt archive file is skipped in favour of an older renderable one
	f2 := newRgFixture(t)
	payload = rgPayload("mcp__srv__fetch", input, f2.sid)
	fp := ptToolFingerprint("mcp__srv__fetch", input)
	mk := func(id string, ago time.Duration) string {
		return `{"tool_name": "mcp__srv__fetch", "tool_use_id": "` + id + `", "args_hash": "` + fp + `", "tokens_est": 0, "timestamp": "` + rgTS(ago) + `"}`
	}
	if err := os.WriteFile(filepath.Join(f2.archive, "manifest.jsonl"), []byte(mk("older", 20*time.Second)+"\n"+mk("newer", 10*time.Second)+"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "{not json", `[1]`, `{"response": ""}`, `{"response": 5}`} {
		if err := os.WriteFile(filepath.Join(f2.archive, "newer.json"), []byte(bad), 0o666); err != nil {
			t.Fatal(err)
		}
		f2.writeEntry("older", "ok")
		out, ok := rgRun(t, payload)
		if !ok || !strings.Contains(out, "(id older)") {
			t.Errorf("bad %q: ok=%v out=%q", bad, ok, out)
		}
	}
}

func TestRgISOEpoch(t *testing.T) {
	cases := []struct {
		in   string
		want float64
		st   int
	}{
		{"2026-12-01T10:00:00+00:00", 1796119200, rgTSOK},
		{"2026-12-01T10:00:00.500000+00:00", 1796119200.5, rgTSOK},
		{"2026-12-01T10:00:00Z", 1796119200, rgTSOK},
		{"2026-12-01T12:00:00+02:00", 1796119200, rgTSOK},
		{"2026-12-01 10:00:00-01:30", 1796124600, rgTSOK},
		{"None", 0, rgTSInvalid},
		{"", 0, rgTSInvalid},
		{"2026-02-30T10:00:00+00:00", 0, rgTSInvalid},
		{"2026-12-01T10:00:00", 0, rgUnsure},
		{"20261201", 0, rgUnsure},
		{"1796119200.5", 0, rgUnsure},
	}
	for _, c := range cases {
		got, st := rgISOEpoch(c.in)
		if st != c.st || (st == rgTSOK && got != c.want) {
			t.Errorf("%q: got %v/%d want %v/%d", c.in, got, st, c.want, c.st)
		}
	}
}

func TestRgPins(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rgPins {
		blob, ok := cachedBlobID(filepath.Join(root, filepath.FromSlash(p.rel)))
		if !ok || blob != p.blob {
			t.Errorf("%s: blob %s, pinned %s: re-check native/toidx/rg_guard.go against it, then update the pin", p.rel, blob, p.blob)
		}
	}
}

func TestRgEligible(t *testing.T) {
	if !rgEligible(rgScriptRel, []string{"--quiet"}) {
		t.Error("the hooks.json entry must be eligible")
	}
	for _, args := range [][]string{nil, {"--verbose"}, {"--quiet", "x"}} {
		if rgEligible(rgScriptRel, args) {
			t.Errorf("%v", args)
		}
	}
	if rgEligible("hooks/other.py", []string{"--quiet"}) {
		t.Error("other script")
	}
}
