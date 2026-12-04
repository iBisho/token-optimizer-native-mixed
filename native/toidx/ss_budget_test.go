package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ssBudgetCtx is a runner context whose environment is exactly env.
func ssBudgetCtx(t *testing.T, payload string, env map[string]string) *ssCtx {
	t.Helper()
	b := newUPSBox(t)
	c := ssQCtx(t, b, payload)
	c.env.lookup = func(k string) (string, bool) {
		if k == "TOKEN_OPTIMIZER_SNAPSHOT_DIR" {
			return b.snap, true
		}
		v, ok := env[k]
		return v, ok
	}
	return c
}

func ssBudgetDB(t *testing.T, c *ssCtx, create bool) string {
	t.Helper()
	p, ok := c.env.trendsDB()
	if !ok {
		t.Fatal("no trends.db path")
	}
	if create {
		if err := os.WriteFile(p, nil, 0o666); err != nil { // an empty file is a valid SQLite database
			t.Fatal(err)
		}
	}
	return p
}

func ssBudgetRows(t *testing.T, p string) [][]any {
	t.Helper()
	db, err := pyConnect(p, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	rows, err := db.query("SELECT event_id, session_id, project, transcript_path, budget, observed_at FROM setup_budget_observations")
	if err != nil {
		return nil
	}
	return rows
}

const ssBudgetPayload = `{"session_id": "sess-1", "cwd": "C:\\Users\\me\\My Proj", "transcript_path": "C:\\Users\\me\\.claude\\projects\\p\\sess-1.jsonl"}`

func TestSsBudgetObserveRow(t *testing.T) {
	for raw, want := range map[string]any{"": nil, " 1_000 ": int64(1000), "-5": nil, "abc": nil, "0": int64(0), "unset": nil} {
		env := map[string]string{"SLASH_COMMAND_TOOL_CHAR_BUDGET": raw}
		if raw == "unset" {
			env = map[string]string{}
		}
		c := ssBudgetCtx(t, ssBudgetPayload, env)
		p := ssBudgetDB(t, c, true)
		if why := ssQTry(func() { ssObserveBudget(c) }); why != "" {
			t.Fatalf("%q: handed off: %s", raw, why)
		}
		rows := ssBudgetRows(t, p)
		if len(rows) != 1 {
			t.Fatalf("%q: rows %v", raw, rows)
		}
		r := rows[0]
		if r[1] != "sess-1" || r[2] != "C--Users-me-My-Proj" || r[3] != `C:\Users\me\.claude\projects\p\sess-1.jsonl` || r[4] != want {
			t.Errorf("%q: row %v", raw, r)
		}
		stamp, _ := r[5].(string)
		if _, err := time.Parse("2006-01-02T15:04:05.999999-07:00", stamp); err != nil {
			t.Errorf("observed_at %q: %v", stamp, err)
		}
		budgetJSON := "null"
		if n, ok := want.(int64); ok {
			budgetJSON = itoa64(n)
		}
		identity := `["sess-1","C--Users-me-My-Proj","C:\\Users\\me\\.claude\\projects\\p\\sess-1.jsonl",` + budgetJSON + `,"` + stamp + `"]`
		sum := sha256.Sum256([]byte(identity))
		if r[0] != hex.EncodeToString(sum[:]) {
			t.Errorf("%q: event_id %v, want sha256(%s)", raw, r[0], identity)
		}
		db, _ := pyConnect(p, time.Second, false)
		row, err := db.queryRow("SELECT sql FROM sqlite_master WHERE name='setup_budget_observations'")
		db.close()
		// SQLite keeps the statement minus "IF NOT EXISTS", as it does for Python.
		if err != nil || row == nil || row[0] != strings.Replace(ssBudgetSchema, " IF NOT EXISTS", "", 1) {
			t.Errorf("schema %v (%v)", row, err)
		}
	}
}

func TestSsBudgetObserveSkips(t *testing.T) {
	cases := map[string]struct {
		payload string
		env     map[string]string
		create  bool
	}{
		"remote":           {ssBudgetPayload, map[string]string{"CLAUDE_CODE_REMOTE": "True"}, true},
		"no trends.db":     {ssBudgetPayload, nil, false},
		"relative cwd":     {`{"session_id": "s", "cwd": "proj", "transcript_path": "C:\\t.jsonl"}`, nil, true},
		"drive-relative":   {`{"session_id": "s", "cwd": "C:proj", "transcript_path": "C:\\t.jsonl"}`, nil, true},
		"numeric cwd":      {`{"session_id": "s", "cwd": 5, "transcript_path": "C:\\t.jsonl"}`, nil, true},
		"no transcript":    {`{"session_id": "s", "cwd": "C:\\p"}`, nil, true},
		"numeric session":  {`{"session_id": 7, "cwd": "C:\\p", "transcript_path": "C:\\t.jsonl"}`, nil, true},
		"empty session":    {`{"session_id": "", "cwd": "C:\\p", "transcript_path": "C:\\t.jsonl"}`, nil, true},
	}
	for name, tc := range cases {
		c := ssBudgetCtx(t, tc.payload, tc.env)
		p := ssBudgetDB(t, c, tc.create)
		if why := ssQTry(func() { ssObserveBudget(c) }); why != "" {
			t.Fatalf("%s: handed off: %s", name, why)
		}
		if !tc.create {
			if ptQExists(p) {
				t.Errorf("%s: a missing trends.db was created", name)
			}
			continue
		}
		if rows := ssBudgetRows(t, p); len(rows) != 0 {
			t.Errorf("%s: rows %v", name, rows)
		}
		db, _ := pyConnect(p, time.Second, false)
		row, _ := db.queryRow("SELECT 1 FROM sqlite_master WHERE name='setup_budget_observations'")
		db.close()
		if row != nil {
			t.Errorf("%s: the table was created", name)
		}
	}
}

func TestSsBudgetObserveRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		payload string
		env     map[string]string
	}{
		"rooted cwd":       {`{"session_id": "s", "cwd": "\\p", "transcript_path": "C:\\t.jsonl"}`, nil},
		"unc transcript":   {`{"session_id": "s", "cwd": "C:\\p", "transcript_path": "\\\\srv\\share\\t.jsonl"}`, nil},
		"arabic digits":    {ssBudgetPayload, map[string]string{"SLASH_COMMAND_TOOL_CHAR_BUDGET": "\u0661\u0662"}},
		"beyond int64":     {ssBudgetPayload, map[string]string{"SLASH_COMMAND_TOOL_CHAR_BUDGET": "99999999999999999999"}},
	} {
		c := ssBudgetCtx(t, tc.payload, tc.env)
		p := ssBudgetDB(t, c, true)
		if why := ssQTry(func() { ssObserveBudget(c) }); why == "" {
			t.Errorf("%s: want a hand-off", name)
		}
		if rows := ssBudgetRows(t, p); len(rows) != 0 {
			t.Errorf("%s: wrote before handing off: %v", name, rows)
		}
	}
}

func TestSsBudgetHelpers(t *testing.T) {
	for in, want := range map[string]string{`C:\Users\me`: "C--Users-me", "ü/x_1": "--x-1", "": ""} {
		if got := ssEncodeProject(in); got != want {
			t.Errorf("encode_project(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]bool{`C:\x`: true, "C:/x": true, "1:\\": true, "C:": false, "C:x": false, "x": false, "": false, filepath.Join("a", "b"): false} {
		if got := ssPyIsAbs(in); got != want {
			t.Errorf("isabs(%q) = %v, want %v", in, got, want)
		}
	}
}
