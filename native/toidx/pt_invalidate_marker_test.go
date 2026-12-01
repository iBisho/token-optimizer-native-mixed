package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPtPlanMarker(t *testing.T) {
	lang := func() (string, bool) { return "go", true }
	cases := []struct {
		name    string
		raw     any
		action  ptMarkerAction
		pattern string
		value   string
		ok      bool
	}{
		{"missing", nil, ptMarkerNothing, "", "", true},
		{"cleared", "", ptMarkerNothing, "", "", true},
		{"int zero", int64(0), ptMarkerNothing, "", "", true},
		{"int truthy", int64(5), ptMarkerNothing, "", "", false},
		{"corrupt", "{not json", ptMarkerClear, "", "", true},
		{"corrupt trailing", `{"a": 1} x`, ptMarkerClear, "", "", true},
		{"list", `[1]`, ptMarkerNothing, "", "", true},
		{"number", `0`, ptMarkerNothing, "", "", true},
		{"null", `null`, ptMarkerNothing, "", "", true},
		{"resolved", `{"lang": "python", "resolved": 1}`, ptMarkerNothing, "", "", true},
		{"resolved float", `{"lang": "python", "resolved": 0.5}`, ptMarkerNothing, "", "", true},
		{"lone surrogate", `{"lang": "\ud800"}`, ptMarkerNothing, "", "", false},
		{"shadow", `{"ts": 1764577000.123456, "lang": "python", "band": "16-64KB", "ratio": 0.5, "resolved": 0}`,
			ptMarkerResolve, "python|16-64KB", `{"ts": 1764577000.123456, "lang": "python", "band": "16-64KB", "ratio": 0.5, "resolved": 1}`, true},
		{"no band", `{"lang": "python", "resolved": 0}`, ptMarkerResolve, "python", `{"lang": "python", "resolved": 1}`, true},
		{"null band", `{"lang": "python", "band": null}`, ptMarkerResolve, "python", `{"lang": "python", "band": null, "resolved": 1}`, true},
		{"empty band", `{"lang": "python", "band": ""}`, ptMarkerResolve, "python", `{"lang": "python", "band": "", "resolved": 1}`, true},
		{"no lang", `{"band": "b"}`, ptMarkerResolve, "go|b", `{"band": "b", "resolved": 1}`, true},
		{"falsy lang", `{"lang": 0, "band": "b"}`, ptMarkerResolve, "go|b", `{"lang": 0, "band": "b", "resolved": 1}`, true},
		{"unicode", `{"lang": "py` + "\xc3\xa9" + `", "n": [1, 2.0, true, null], "resolved": false}`,
			ptMarkerResolve, "py\xc3\xa9", `{"lang": "py` + `\` + `u00e9", "n": [1, 2.0, true, null], "resolved": 1}`, true}, // ensure_ascii escapes the value
		{"duplicate keys", `{"lang": "a", "resolved": 0, "lang": "b"}`, ptMarkerResolve, "b", `{"lang": "b", "resolved": 1}`, true},
		{"truthy non-str lang", `{"lang": 3}`, ptMarkerNothing, "", "", false},
		{"truthy non-str band", `{"lang": "x", "band": ["a"]}`, ptMarkerNothing, "", "", false},
	}
	for _, c := range cases {
		got, ok := ptPlanMarker(c.raw, lang)
		if ok != c.ok || (ok && (got.action != c.action || got.pattern != c.pattern || got.newValue != c.value)) {
			t.Errorf("%s: got %+v ok=%v, want action=%v pattern=%q value=%q ok=%v", c.name, got, ok, c.action, c.pattern, c.value, c.ok)
		}
	}
	if _, ok := ptPlanMarker(`{"band": "b"}`, func() (string, bool) { return "", false }); ok {
		t.Error("language not judged must hand off")
	}
}

func TestPtEditResolvesFirstReadMarkers(t *testing.T) {
	snap, home := ptSandbox(t)
	file := filepath.Join(home, "big.py")
	write(t, file, "x = 1\n")
	real, ok := ptResolveExisting(file)
	if !ok {
		t.Fatal("resolve")
	}
	red, ok := redactCredentials(real, false)
	if !ok {
		t.Fatal("redact")
	}
	const sid = "11111111-2222-4333-8444-555566667777"
	shadowKey, activeKey := "shadow_fr:"+red, "active_fr:"+red
	seed := func(kv map[string]string) {
		s := newPtStore(snap, sid)
		defer s.close()
		db, err := s.connect()
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{shadowKey, activeKey} {
			if v, ok := kv[k]; ok {
				ptSetMeta(db, k, v)
			}
		}
	}
	meta := func(key string) any {
		s := newPtStore(snap, sid)
		defer s.close()
		v, present, err := s.getMeta(key)
		if err != nil || !present {
			t.Fatalf("meta %s: %v %v", key, present, err)
		}
		return v
	}
	edit := func() {
		payload := `{"tool_name":"Edit","session_id":"` + sid + `","tool_input":{"file_path":"` + strings.ReplaceAll(file, `\`, `\\`) + `"}}`
		in, ok := ptParsePayload([]byte(payload))
		if !ok {
			t.Fatal("parse")
		}
		p := ptPlanPostTool(in, time.Now())
		if p == nil {
			t.Fatalf("marker edit not native (hand-off %q)", ptWhy)
		}
		var out, errb bytes.Buffer
		p.execute(&out, &errb)
		if out.String() != "" || errb.String() != "" {
			t.Fatalf("printed %q %q", out.String(), errb.String())
		}
	}
	events := func() [][]any {
		db, err := pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
		if err != nil {
			t.Fatal(err)
		}
		defer db.close()
		rows, err := db.query("SELECT session_id, session_uuid, feature, command_pattern, original_tokens, compressed_tokens, " +
			"compression_ratio, quality_preserved, verified, detail, model, tier, origin FROM compression_events ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}

	seed(map[string]string{
		shadowKey: `{"ts": 1764577000.123456, "lang": "python", "band": "16-64KB", "ratio": 0.5, "resolved": 0}`,
		activeKey: `{"ts": 1764577001.5, "lang": "go", "resolved": 0}`,
	})
	edit()
	rows := events()
	want := [][]any{
		{sid, sid, "first_read_edit_followup", "python|16-64KB", int64(0), int64(0), 0.0, int64(0), int64(0),
			"shadow first-read followed by edit", "unknown", "opportunity", "local"},
		{sid, sid, "first_read_edit_followup", "go", int64(0), int64(0), 0.0, int64(0), int64(1),
			"active first-read skeleton followed by edit", "unknown", "measured", "local"},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows %v", rows)
	}
	for i := range want {
		for k := range want[i] {
			if rows[i][k] != want[i][k] {
				t.Errorf("row %d col %d: %v want %v", i, k, rows[i][k], want[i][k])
			}
		}
	}
	if v := meta(shadowKey); v != `{"ts": 1764577000.123456, "lang": "python", "band": "16-64KB", "ratio": 0.5, "resolved": 1}` {
		t.Errorf("shadow marker %q", v)
	}
	if v := meta(activeKey); v != `{"ts": 1764577001.5, "lang": "go", "resolved": 1}` {
		t.Errorf("active marker %q", v)
	}
	edit() // resolved markers count once
	if n := len(events()); n != 2 {
		t.Errorf("second edit logged %d events", n)
	}

	// A corrupt marker is cleared, and logs nothing.
	seed(map[string]string{shadowKey: "{broken", activeKey: ""})
	edit()
	if v := meta(shadowKey); v != "" {
		t.Errorf("corrupt marker kept %q", v)
	}
	if n := len(events()); n != 2 {
		t.Errorf("corrupt marker logged %d events", n)
	}

	// A marker whose outcome is not reproducible hands the edit to Python.
	seed(map[string]string{shadowKey: `{"lang": 3}`})
	payload := `{"tool_name":"Edit","session_id":"` + sid + `","tool_input":{"file_path":"` + strings.ReplaceAll(file, `\`, `\\`) + `"}}`
	in, _ := ptParsePayload([]byte(payload))
	ptWhy = ""
	if ptPlanPostTool(in, time.Now()) != nil {
		t.Error("non-str marker lang stayed native")
	}
	if ptWhy != "edit_first_read_marker" {
		t.Errorf("hand-off reason %q", ptWhy)
	}
	ptWhy = ""
}
