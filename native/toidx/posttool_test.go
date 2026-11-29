package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func postToolEnv(t *testing.T) string {
	t.Helper()
	snap := t.TempDir()
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	t.Setenv("TOKEN_OPTIMIZER_COVERAGE_FUNNEL", "")
	return snap
}

func TestPostToolNoOpPayloads(t *testing.T) {
	postToolEnv(t)
	now := time.Now()
	cases := []struct {
		payload string
		want    bool
	}{
		// Python reads {} for these: nothing but the idle throttle tick.
		{"", true},
		{`{}`, true},
		{` {"tool_name": "WebFetch", "session_id": "s1"} `, true},
		{`{"tool_name": null, "session_id": ""}`, true},
		{`{"tool_name": "", "session_id": 0}`, true},
		{`{"tool_name": "Bash", "tool_name": "WebFetch"}`, true}, // last key wins
		// A handler matches (re.search): real work.
		{`{"tool_name": "Bash", "session_id": "s1"}`, false},
		{`{"tool_name": "WebFetch", "tool_name": "Read"}`, false},
		{`{"tool_name": "TodoWrite"}`, false},
		{`{"tool_name": "NotebookEdit"}`, false},
		{`{"tool_name": "mcp__srv__tool"}`, false},
		{`{"tool_name": "PowerShell"}`, false},
		{`{"tool_name": "Agent"}`, false},
		// str() of a truthy non-string: not ported.
		{`{"tool_name": {"Read": 1}}`, false},
		{`{"tool_name": 5}`, false},
		{`{"session_id": 7}`, false},
		// Session ids that are not one plain file-name part.
		{`{"session_id": "a/b"}`, false},
		{`{"session_id": "..\\x"}`, false},
		// Payloads Python may read differently, or warns about.
		{`not json`, false},
		{`[1]`, false},
		{`null`, false},
		{`{"a": NaN}`, false},
		{"\xef\xbb\xbf{}", false}, // UTF-8 BOM
		{"{\"tool_name\": \"x\xff\"}", false},
		{`{"a": 1} {"b": 2}`, false},
		// PostToolUseFailure: the handler returns before the thrash guard.
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": "Bash", "error": "Command timed out", "tool_input": {"command": "x"}}`, true},
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": "Read", "error": "Exit code 1\nx", "tool_input": {"command": "x"}}`, true},
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": ["Bash"], "error": "Exit code 1", "tool_input": {"command": "x"}}`, true},
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": "Bash", "error": 1, "tool_input": {"command": "x"}}`, true},
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": "Bash", "error": "Exit code 1"}`, true},
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": "Bash", "error": "Exit code 1", "tool_input": {"command": ""}}`, true},
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": "Bash", "error": "Exit code 1", "tool_input": ["x"]}`, true},
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": "Bash", "error": "Exit code 1", "tool_input": 0}`, true},
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": "Bash", "error": "Exit code 1\nboom", "tool_input": {"command": "x"}}`, false},
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": "PowerShell", "error": "Exit code 2", "tool_input": {"command": 5}}`, false},
		{`{"hook_event_name": "PostToolUseFailure", "tool_name": "Bash", "error": "Exit code x", "tool_input": {"command": "x"}}`, false}, // conservative
		// Another event name takes the PostToolUse path.
		{`{"hook_event_name": "PostToolUse", "tool_name": "Bash", "error": "x"}`, false},
		{`{"hook_event_name": 5, "tool_name": "WebFetch"}`, true},
	}
	for _, c := range cases {
		if got := postToolNoOp([]byte(c.payload), now); got != c.want {
			t.Errorf("%q: no-op = %v, want %v", c.payload, got, c.want)
		}
	}
}

func TestPostToolQualityThrottle(t *testing.T) {
	snap := postToolEnv(t)
	payload := []byte(`{"tool_name": "WebFetch", "session_id": "s1"}`)
	now := time.Now()
	if !postToolNoOp(payload, now) {
		t.Fatal("no cache file: the throttle-only tick is a no-op")
	}
	q := filepath.Join(snap, "quality-cache-s1.json")
	write(t, q, "{}")
	for _, c := range []struct {
		age  time.Duration
		want bool
	}{
		{0, true},
		{90 * time.Second, true},
		{110 * time.Second, false}, // close to due: Python decides
		{time.Hour, false},
		{-time.Hour, true}, // mtime in the future: not due
	} {
		mt := now.Add(-c.age)
		if err := os.Chtimes(q, mt, mt); err != nil {
			t.Fatal(err)
		}
		if got := postToolNoOp(payload, now); got != c.want {
			t.Errorf("cache age %v: no-op = %v, want %v", c.age, got, c.want)
		}
	}
	t.Setenv("TOKEN_OPTIMIZER_COVERAGE_FUNNEL", "1")
	if postToolNoOp([]byte(`{}`), now) {
		t.Fatal("the coverage funnel always runs the tick")
	}
}

func TestPostToolSnapshotDirOrder(t *testing.T) {
	postToolEnv(t)
	data := t.TempDir()
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", "  ")
	t.Setenv("CLAUDE_PLUGIN_DATA", data)
	write(t, filepath.Join(data, "quality-cache-s2.json"), "{}")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(data, "quality-cache-s2.json"), old, old); err != nil {
		t.Fatal(err)
	}
	if postToolNoOp([]byte(`{"tool_name": "WebFetch", "session_id": "s2"}`), time.Now()) {
		t.Fatal("a blank snapshot dir falls back to CLAUDE_PLUGIN_DATA, where the tick is due")
	}
	t.Setenv("CLAUDE_PLUGIN_DATA", "relative/dir")
	if postToolNoOp([]byte(`{"tool_name": "WebFetch", "session_id": "s2"}`), time.Now()) {
		t.Fatal("a relative snapshot dir goes to Python")
	}
}

// The repo's Python must be the code postToolNoOp mirrors. When this fails,
// re-read posttooluse_runner.main, hook_fastpath and hook_io against
// posttool.go, then update postToolPins with `git hash-object <file>`.
func TestPostToolPins(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, pin := range postToolPins {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(pin.rel)))
		if err != nil {
			t.Fatal(err)
		}
		if got := gitBlobID(data); got != pin.blob {
			t.Errorf("%s changed: blob %s, pinned %s", pin.rel, got, pin.blob)
		}
	}
	if !postToolPinsMatch(root) {
		t.Fatal("postToolPinsMatch(repo root) = false")
	}
	if postToolPinsMatch(t.TempDir()) {
		t.Fatal("a tree without the pinned files must not match")
	}
}

func TestGitBlobID(t *testing.T) {
	// `git hash-object` of "hello\n".
	if got := gitBlobID([]byte("hello\r\n")); got != "ce013625030ba8dba906f756967f9e9ca394464a" {
		t.Fatalf("blob id = %s", got)
	}
}

type bufCloser struct {
	bytes.Buffer
	closed bool
}

func (b *bufCloser) Close() error { b.closed = true; return nil }

func TestReadHookInputEOF(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	payload := bytes.Repeat([]byte("x"), 200_000)
	go func() { w.Write(payload); w.Close() }()
	in := readHookInput(r, 1<<20, 2*time.Second, 5*time.Second)
	if !in.eof || !bytes.Equal(in.buf, payload) {
		t.Fatalf("eof=%v len=%d", in.eof, len(in.buf))
	}
	var out bufCloser
	in.feed(&out)
	if !out.closed || !bytes.Equal(out.Bytes(), payload) {
		t.Fatal("feed must pass the bytes through and close")
	}
}

func TestReadHookInputHandsOverTheRest(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// Over the cap: the decision is skipped and the stream goes on.
	big := bytes.Repeat([]byte("y"), 300_000)
	go func() { w.Write(big); w.Close() }()
	in := readHookInput(r, 100_000, 2*time.Second, 5*time.Second)
	if in.eof || len(in.buf) <= 100_000 {
		t.Fatalf("eof=%v len=%d", in.eof, len(in.buf))
	}
	var out bufCloser
	in.feed(&out)
	if !bytes.Equal(out.Bytes(), big) {
		t.Fatalf("forwarded %d bytes, want %d", out.Len(), len(big))
	}

	// Silence: the writer pauses without closing.
	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	w2.Write([]byte(`{"a":`))
	in = readHookInput(r2, 1<<20, 50*time.Millisecond, 5*time.Second)
	if in.eof || string(in.buf) != `{"a":` {
		t.Fatalf("eof=%v buf=%q", in.eof, in.buf)
	}
	go func() { w2.Write([]byte(` 1}`)); w2.Close() }()
	out = bufCloser{}
	in.feed(&out)
	if out.String() != `{"a": 1}` {
		t.Fatalf("forwarded %q", out.String())
	}
}

func TestPostToolEligible(t *testing.T) {
	if !postToolEligible("hooks/posttooluse_runner.py", nil) {
		t.Fatal("the PostToolUse entry has no arguments")
	}
	if postToolEligible("hooks/posttooluse_runner.py", []string{"x"}) || postToolEligible("hooks/stop_runner.py", nil) {
		t.Fatal("only the bare PostToolUse runner")
	}
}
