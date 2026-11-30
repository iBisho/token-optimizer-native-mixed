package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPyDumps(t *testing.T) {
	bs := `\` // escapes are spelled out so no tool can turn them into characters
	asciiWant := `"` + bs + "u00e9" + bs + "u007f" + bs + "ud83d" + bs + "ude00" + `"`
	sum := func(a, b float64) float64 { return a + b } // a constant 0.1+0.2 is exactly 0.3
	cases := []struct {
		v    any
		ea   bool
		want string
	}{
		{pyObj{{"a", 1}, {"b", "x\ny"}}, false, `{"a": 1, "b": "x\ny"}`},
		{"é \x7f\x01", false, "\"é \x7f\\u0001\""},
		// ensure_ascii=True escapes everything outside " ".."~", DEL included
		// (json.encoder ESCAPE_ASCII = r'([\\"]|[^\ -~])').
		{"\xc3\xa9\x7f\xf0\x9f\x98\x80", true, asciiWant},
		{[]any{json.Number("1.10"), json.Number("10"), json.Number("1e400"), nil, true}, true, `[1.1, 10, Infinity, null, true]`},
		{map[string]any{"b": 1, "a": []any{}}, true, `{"a": [], "b": 1}`},
		{1.0, true, `1.0`},
		{sum(0.1, 0.2), true, `0.30000000000000004`},
		{0.3, true, `0.3`},
	}
	for _, c := range cases {
		if got := pyDumps(c.v, c.ea, true); got != c.want {
			t.Errorf("pyDumps(%#v) = %s, want %s", c.v, got, c.want)
		}
	}
}

func TestPtParsePayload(t *testing.T) {
	ok := []string{``, `{}`, `{"a":"😀"}`, `{"a":[1,2,{"b":null}]}`}
	bad := []string{` `, `[]`, `{"a":"\ud83d"}`, `{"a":"\ude00"}`, `{"a":NaN}`, `{"a":"\ud83dx"}`,
		`{"a":` + strings.Repeat("[", 500) + strings.Repeat("]", 500) + `}`}
	for _, s := range ok {
		if _, good := ptParsePayload([]byte(s)); !good {
			t.Errorf("refused %q", s)
		}
	}
	for _, s := range bad {
		if _, good := ptParsePayload([]byte(s)); good {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestIsDML(t *testing.T) {
	yes := []string{"INSERT INTO x", "  insert or replace", "-- c\nUPDATE t", "/* x */ DELETE FROM t", "REPLACE INTO t"}
	no := []string{"SELECT 1", "PRAGMA x", "CREATE TABLE t(x)", "BEGIN IMMEDIATE", "WITH x AS (SELECT 1) INSERT INTO t SELECT 1"}
	for _, s := range yes {
		if !isDML(s) {
			t.Errorf("isDML(%q) = false", s)
		}
	}
	for _, s := range no {
		if isDML(s) {
			t.Errorf("isDML(%q) = true", s)
		}
	}
}

func TestPyStrHelpers(t *testing.T) {
	s := "aé😀b"
	if pyStrLen(s) != 4 || pyHead(s, 2) != "aé" || pyTail(s, 2) != "😀b" || pySliceFrom(s, 3) != "b" {
		t.Fatal("code point helpers")
	}
	if n, ok := pyParseIntStr(" 1_000 "); !ok || n != 1000 {
		t.Fatal("pyParseIntStr")
	}
	if _, ok := pyParseIntStr("1__0"); ok {
		t.Fatal("pyParseIntStr accepted 1__0")
	}
}

func TestDetectMode(t *testing.T) {
	cases := []struct {
		b    []string
		err  bool
		want string
	}{
		{[]string{"edit", "edit"}, false, "general"},
		{[]string{"bash_git", "bash_infra", "bash_install"}, false, "infra"},
		{[]string{"read", "read", "read", "edit"}, true, "debug"},
		{[]string{"edit", "edit", "edit", "edit"}, false, "code"},
		{[]string{"read", "read", "read", "read"}, false, "review"},
		{[]string{"web", "web", "web"}, false, "review"},
		{[]string{"edit", "edit", "bash_other", "bash_other"}, false, "code"},
		{[]string{"mcp", "mcp", "mcp"}, false, "general"},
	}
	for _, c := range cases {
		if got := detectMode(c.b, c.err); got != c.want {
			t.Errorf("detectMode(%v,%v) = %s, want %s", c.b, c.err, got, c.want)
		}
	}
}

// TestPtStoreSpool: a fresh store gets Python's schema and a spooled
// activity event lands in activity_log with the mode in session_meta.
func TestPtStoreSpool(t *testing.T) {
	snap := t.TempDir()
	s := newPtStore(snap, "sess-1")
	defer s.close()
	for i := 0; i < 3; i++ {
		if err := s.enqueue(pyObj{{"kind", "activity"}, {"tool_name", "Edit"}, {"bucket", "edit"}, {"has_error", 0}, {"timestamp", ptNow()}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.enqueue(pyObj{{"kind", "file_edit"}, {"fingerprint", "abc"}}); err != nil {
		t.Fatal(err)
	}
	db, err := s.connect()
	if err != nil {
		t.Fatal(err)
	}
	row, err := db.queryRow("SELECT COUNT(*) FROM activity_log")
	if err != nil || row[0].(int64) != 3 {
		t.Fatalf("activity rows: %v %v", row, err)
	}
	for key, want := range map[string]string{"current_mode": "general", "checkpoint_edit:abc": "1", "_schema_version": "2"} {
		v, ok, err := s.getMeta(key)
		if err != nil || !ok || v.(string) != want {
			t.Errorf("meta %s = %v %v %v", key, v, ok, err)
		}
	}
	row, err = db.queryRow("SELECT COUNT(*) FROM spool_receipts")
	if err != nil || row[0].(int64) != 0 {
		t.Errorf("receipts left: %v %v", row, err)
	}
	left, _ := filepath.Glob(filepath.Join(snap, "session-store", "sess-1.spool", "*"))
	if len(left) != 0 {
		t.Errorf("spool files left: %v", left)
	}
	if _, err := db.queryRow("SELECT rowid FROM tool_outputs_fts LIMIT 1"); err != nil {
		t.Errorf("fts mirror missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(snap, "session-store", "sess-1.db")); err != nil {
		t.Fatal(err)
	}
}

// TestPtSpoolFileBytes: the pending file is json.dumps(dict(data, id=...),
// ensure_ascii=False).
func TestPtSpoolFileBytes(t *testing.T) {
	rec := append(pyObj{{"kind", "decisions"}, {"decisions", []string{"chose é"}}}, pyKV{"id", "0123"})
	if got, want := pyDumps(rec, false, false), `{"kind": "decisions", "decisions": ["chose é"], "id": "0123"}`; got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}
