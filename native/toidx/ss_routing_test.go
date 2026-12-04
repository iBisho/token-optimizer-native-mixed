package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type ssRtFixture struct {
	t      *testing.T
	home   string // CLAUDE_DIR
	snap   string
	target string
}

func newSsRtFixture(t *testing.T) *ssRtFixture {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("TOKEN_OPTIMIZER_ROUTING", "")
	t.Setenv("PYTEST_CURRENT_TEST", "")
	f := &ssRtFixture{t: t, home: filepath.Join(tmp, ".claude"), snap: filepath.Join(tmp, "snap")}
	f.target = filepath.Join(f.home, "CLAUDE.md")
	return f
}

// run executes the step: its stdout, or ok=false on a hand-off.
func (f *ssRtFixture) run() (string, bool) {
	f.t.Helper()
	c := &ssCtx{in: map[string]any{}, now: time.Now(), home: f.home, snap: f.snap}
	return ptQTry(func() string {
		ssRoutingDefault(c)
		return c.out.String()
	})
}

func (f *ssRtFixture) read(path string) string {
	f.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return "<missing>"
	}
	return string(data)
}

func (f *ssRtFixture) write(path, content string) {
	f.t.Helper()
	ptQWrite(f.t, path, content)
}

func ssRtMsg(notices ...string) string {
	var b strings.Builder
	for _, n := range notices {
		b.WriteString(pyDumps(pyObj{{"systemMessage", n}}, true, false) + "\n")
	}
	return b.String()
}

func ssRtBlock(stamp string) string {
	return ssRoutingOpen + "\n" + ssRoutingBody + "\n<!-- updated " + stamp + "T00:00 -->\n" + ssRoutingClose
}

func TestSsRoutingBlockText(t *testing.T) {
	// pricing.generate_model_routing_block(trends={}) on runtime "claude".
	want := "## Model & Effort Routing (by Token Optimizer)\n" +
		"For each task pick both a model and an effort level. Effort maps to this platform's thinking budget.\n" +
		"- Easy (typo, rename, format, grep, single-file): haiku at low effort.\n" +
		"- Standard (a bounded feature or fix): sonnet at medium effort.\n" +
		"- Hard (security, migrations, concurrency, architecture): opus at high effort.\n" +
		"- The cheapest models (haiku) and the lowest efforts are for easy work only. Never route a significant task there.\n" +
		"- For a specific task, run: `measure.py route --task \"...\"`."
	if ssRoutingBody != want {
		t.Fatalf("block:\n%s", ssRoutingBody)
	}
}

func TestSsRoutingFirstRunThenSteady(t *testing.T) {
	f := newSsRtFixture(t)
	today := ssRoutingToday()
	out, ok := f.run()
	if !ok {
		t.Fatalf("handed off: %s", ptWhy)
	}
	if want := ssRtMsg(ssRoutingNotice, ssRoutingAuditText); out != want {
		t.Fatalf("out %q\nwant %q", out, want)
	}
	if got, want := f.read(f.target), ptQCRLF(ssRtBlock(today)+"\n"); got != want {
		t.Errorf("CLAUDE.md %q\nwant %q", got, want)
	}
	if got := f.read(filepath.Join(f.snap, ssRoutingInjected)); got != today {
		t.Errorf("injected marker %q", got)
	}
	if got := f.read(filepath.Join(f.snap, ssRoutingHistory)); got != `{"injected_at": "`+today+`"}`+"\r\n" {
		t.Errorf("intervals %q", got)
	}
	if got := f.read(filepath.Join(f.snap, ssRoutingAuditOffer)); got != today {
		t.Errorf("audit marker %q", got)
	}

	// steady state: nothing printed, nothing written
	before := map[string]string{}
	stamps := map[string]time.Time{}
	entries, _ := os.ReadDir(f.snap)
	for _, p := range append([]string{f.target}, func() (ps []string) {
		for _, e := range entries {
			ps = append(ps, filepath.Join(f.snap, e.Name()))
		}
		return
	}()...) {
		before[p] = f.read(p)
		st, _ := os.Stat(p)
		stamps[p] = st.ModTime()
	}
	old := time.Now().Add(-time.Hour)
	for p := range before {
		_ = os.Chtimes(p, old, old)
	}
	if out, ok := f.run(); !ok || out != "" {
		t.Fatalf("steady: ok=%v out=%q", ok, out)
	}
	for p, content := range before {
		st, _ := os.Stat(p)
		if f.read(p) != content || !st.ModTime().Equal(old) {
			t.Errorf("%s rewritten", p)
		}
	}
	if after, _ := os.ReadDir(f.snap); len(after) != len(entries) {
		t.Errorf("new files in the snapshot dir: %d -> %d", len(entries), len(after))
	}
}

func TestSsRoutingInsertIntoExisting(t *testing.T) {
	f := newSsRtFixture(t)
	f.write(filepath.Join(f.snap, ssRoutingAuditOffer), "2026-01-01")
	f.write(f.target, "# Mine\nline\r\n\n\n")
	out, ok := f.run()
	if !ok || out != ssRtMsg(ssRoutingNotice) {
		t.Fatalf("ok=%v out=%q", ok, out)
	}
	want := ptQCRLF("# Mine\nline\n\n" + ssRtBlock(ssRoutingToday()) + "\n")
	if got := f.read(f.target); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if _, err := os.Stat(strings.TrimSuffix(f.target, ".md") + "." + itoa64(int64(os.Getpid())) + ".tmp"); err == nil {
		t.Error("temp file left behind")
	}
}

func TestSsRoutingReplacePinnedStamp(t *testing.T) {
	f := newSsRtFixture(t)
	f.write(filepath.Join(f.snap, ssRoutingAuditOffer), "x")
	f.write(filepath.Join(f.snap, ssRoutingInjected), " 2026-01-02\r\n")
	f.write(filepath.Join(f.snap, ssRoutingFailure), "PermissionError")
	f.write(f.target, "top\r\n"+ssRoutingOpen+"\nold advice\n"+ssRoutingClose+"\r\nbottom "+ssRoutingClose+"\r\n")
	out, ok := f.run()
	if !ok || out != ssRtMsg(ssRoutingNotice) {
		t.Fatalf("ok=%v out=%q", ok, out)
	}
	want := ptQCRLF("top\n" + ssRtBlock("2026-01-02") + "\nbottom " + ssRoutingClose + "\n")
	if got := f.read(f.target); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if got := f.read(filepath.Join(f.snap, ssRoutingHistory)); got != "<missing>" {
		t.Errorf("record_injection ran: %q", got)
	}
	if got := f.read(filepath.Join(f.snap, ssRoutingFailure)); got != "<missing>" {
		t.Errorf("failure marker kept: %q", got)
	}
	// and now it is current: unchanged, silent
	if out, ok := f.run(); !ok || out != "" {
		t.Errorf("second run: %v %q", ok, out)
	}
}

func TestSsRoutingUnchangedRestampsMarker(t *testing.T) {
	f := newSsRtFixture(t)
	f.write(filepath.Join(f.snap, ssRoutingAuditOffer), "x")
	today := ssRoutingToday()
	content := "a\r\n\r\n" + ptQCRLF(ssRtBlock(today)) + "\r\n"
	f.write(f.target, content)
	out, ok := f.run()
	if !ok || out != "" {
		t.Fatalf("ok=%v out=%q", ok, out)
	}
	if f.read(f.target) != content {
		t.Error("an unchanged block rewrote the file")
	}
	if got := f.read(filepath.Join(f.snap, ssRoutingInjected)); got != today {
		t.Errorf("injected marker %q", got)
	}
	if got := f.read(filepath.Join(f.snap, ssRoutingHistory)); got != `{"injected_at": "`+today+`"}`+"\r\n" {
		t.Errorf("intervals %q", got)
	}
}

func TestSsRoutingOptOuts(t *testing.T) {
	f := newSsRtFixture(t)
	f.write(filepath.Join(f.snap, ssRoutingRemoved), "2026-02-02")
	out, ok := f.run()
	if !ok || out != ssRtMsg(ssRoutingAuditText) {
		t.Fatalf("removed: ok=%v out=%q", ok, out)
	}
	if f.read(f.target) != "<missing>" {
		t.Error("re-added after an uninstall")
	}

	f = newSsRtFixture(t)
	t.Setenv("TOKEN_OPTIMIZER_ROUTING", " OFF ")
	if out, ok := f.run(); !ok || out != ssRtMsg(ssRoutingAuditText) || f.read(f.target) != "<missing>" {
		t.Errorf("env off: ok=%v out=%q", ok, out)
	}

	f = newSsRtFixture(t)
	t.Setenv("TOKEN_OPTIMIZER_ROUTING", "")
	t.Setenv("PYTEST_CURRENT_TEST", "x")
	if out, ok := f.run(); !ok || out != "" {
		t.Errorf("pytest: ok=%v out=%q", ok, out)
	}
	if _, err := os.Stat(f.snap); err == nil {
		t.Error("pytest guard wrote files")
	}
}

func TestSsRoutingNonUTF8Target(t *testing.T) {
	f := newSsRtFixture(t)
	f.write(filepath.Join(f.snap, ssRoutingAuditOffer), "x")
	f.write(f.target, "caf\xe9\n")
	out, ok := f.run()
	if !ok || out != "" {
		t.Fatalf("ok=%v out=%q", ok, out)
	}
	if got := f.read(filepath.Join(f.snap, ssRoutingFailure)); got != "UnicodeDecodeError" {
		t.Errorf("failure marker %q", got)
	}
	if f.read(f.target) != "caf\xe9\n" || f.read(filepath.Join(f.snap, ssRoutingInjected)) != "<missing>" {
		t.Error("file or injected marker touched")
	}
}

func TestSsRoutingAuditOffer(t *testing.T) {
	setup := func(t *testing.T, ledger *string, marker *string) *ssRtFixture {
		f := newSsRtFixture(t)
		t.Setenv("TOKEN_OPTIMIZER_ROUTING", "0")
		if ledger != nil {
			f.write(filepath.Join(f.snap, ssRoutingTrimsFile), *ledger)
		}
		if marker != nil {
			f.write(filepath.Join(f.snap, ssRoutingAuditOffer), *marker)
		}
		return f
	}
	s := func(v string) *string { return &v }
	cases := []struct {
		name           string
		ledger, marker *string
		want           string
	}{
		{"no ledger", nil, nil, ssRtMsg(ssRoutingAuditText)},
		{"blank ledger", s(" \r\n\n"), nil, ssRtMsg(ssRoutingAuditText)},
		{"garbage ledger", s("not json\n{oops\n"), nil, ssRtMsg(ssRoutingAuditText)},
		{"undecodable ledger", s("\xff\xfe\n"), nil, ""},
		{"marker present", nil, s("2026-01-01"), ""},
		{"blank marker offers again", nil, s(" \n"), ssRtMsg(ssRoutingAuditText)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := setup(t, c.ledger, c.marker)
			out, ok := f.run()
			if !ok || out != c.want {
				t.Fatalf("ok=%v out=%q want %q", ok, out, c.want)
			}
			if c.marker == nil && f.read(filepath.Join(f.snap, ssRoutingAuditOffer)) != ssRoutingToday() {
				t.Error("audit marker not written")
			}
		})
	}
	f := setup(t, s(`{"kind": "trim"}`+"\n"), nil)
	if _, ok := f.run(); ok {
		t.Error("a ledger with records must hand off")
	}
	if f.read(filepath.Join(f.snap, ssRoutingAuditOffer)) != "<missing>" {
		t.Error("hand-off after a write")
	}
}

func TestSsRoutingAppendInterval(t *testing.T) {
	dir := t.TempDir()
	inj, rem := "2026-01-01", "2026-02-0é"
	if !ssRoutingAppendInterval(dir, pyObj{{"injected_at", "2026-03-03"}}, &inj, &rem) {
		t.Fatal("append failed")
	}
	data, _ := os.ReadFile(filepath.Join(dir, ssRoutingHistory))
	want := `{"injected_at": "2026-01-01"}` + "\r\n" + "{\"removed_at\": \"2026-02-0\\u00e9\"}" + "\r\n" + `{"injected_at": "2026-03-03"}` + "\r\n"
	if string(data) != want {
		t.Errorf("got %q", data)
	}
	// an existing history gets the event only
	if !ssRoutingAppendInterval(dir, pyObj{{"removed_at", "x"}}, &inj, nil) {
		t.Fatal("append failed")
	}
	data, _ = os.ReadFile(filepath.Join(dir, ssRoutingHistory))
	if string(data) != want+`{"removed_at": "x"}`+"\r\n" {
		t.Errorf("got %q", data)
	}
}

func TestSsRoutingPins(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range append(append([]struct{ rel, blob string }(nil), ssRoutingPins...), ssCodemapPins...) {
		blob, ok := cachedBlobID(filepath.Join(root, filepath.FromSlash(p.rel)))
		if !ok || blob != p.blob {
			t.Errorf("%s: blob %s, pinned %s: re-check ss_routing.go / ss_codemap.go against it, then update the pin", p.rel, blob, p.blob)
		}
	}
}
