package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ptQTestEpoch(y, mo, d, h, mi, s int) string {
	return pyFloatStr(float64(time.Date(y, time.Month(mo), d, h, mi, s, 0, time.UTC).Unix()))
}

func ptQSig(name, inputJSON string) string {
	sum := sha256.Sum256([]byte(name + inputJSON))
	return hex.EncodeToString(sum[:])
}

var ptQSimpleLines = []string{
	`{"type":"user","cwd":"C:\\proj","timestamp":"2026-11-30T10:00:00.000Z","message":{"role":"user","content":"Please refactor the parser module so that it handles the edge cases we discussed yesterday"}}`,
	`{"type":"assistant","timestamp":"2026-11-30T10:00:05.000Z","message":{"model":"claude-opus-5-5","stop_reason":"tool_use","usage":{"input_tokens":100,"cache_read_input_tokens":5000,"cache_creation_input_tokens":200},"content":[{"type":"text","text":"I decided to read the file first."},{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"src\\a.py"}}]}}`,
	`{"type":"user","timestamp":"2026-11-30T10:00:06.000Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"x = 1\n"}]}}`,
	`{"type":"system","subtype":"compact_boundary","uuid":"b-1","timestamp":"2026-11-30T10:01:00.000Z","compactMetadata":{"trigger":"auto","preTokens":5300,"postTokens":1200}}`,
	`{"type":"assistant","timestamp":"2026-11-30T10:02:00.000Z","message":{"model":"claude-opus-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"Done."}]}}`,
}

func ptQWriteLines(t *testing.T, lines []string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "s.jsonl")
	ptQWrite(t, p, strings.Join(lines, "\n")+"\n")
	return p
}

func TestPtQualityParseSimple(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	p := ptQWriteLines(t, ptQSimpleLines)
	qd, reason, ok := e.parseJSONLForQuality(p, nil)
	if !ok || reason != "" || qd == nil {
		t.Fatalf("parse: %v %q", ok, reason)
	}
	if len(qd.Messages) != 1 || qd.Messages[0] != (ptQMessage{4, "assistant", 5, false}) {
		t.Errorf("messages %+v", qd.Messages)
	}
	if qd.ContextTokens == nil || *qd.ContextTokens != pyI(1200) {
		t.Errorf("context tokens %+v", qd.ContextTokens)
	}
	if qd.Compactions != 1 || qd.ToolCalls != 1 || qd.TotalEntries != 5 || !qd.SafePause || qd.ParseReason != nil {
		t.Errorf("counters %d %d %d %v %v", qd.Compactions, qd.ToolCalls, qd.TotalEntries, qd.SafePause, qd.ParseReason)
	}
	if qd.Model == nil || *qd.Model != "claude-opus-5-5" || len(qd.Reads) != 0 || len(qd.Decisions) != 0 {
		t.Errorf("model/reads %v %v %v", qd.Model, qd.Reads, qd.Decisions)
	}
	if got := pyFloatStr(*qd.FirstTS); got != ptQTestEpoch(2026, 11, 30, 10, 0, 0) {
		t.Errorf("first_ts %s", got)
	}
	if got := pyFloatStr(*qd.LastTS); got != ptQTestEpoch(2026, 11, 30, 10, 2, 0) {
		t.Errorf("last_ts %s", got)
	}
	wantEvent := `{"boundary_id": "b-1", "ordinal": 1, "line": 3, "ts": "2026-11-30T10:01:00.000Z", "trigger": "auto", ` +
		`"pre_tokens": 5300, "post_tokens": 1200, "host_version": null, "model": "claude-opus-5-5", "pre_seg": 0, ` +
		`"pre_seg_calls": 1, "post_seg_calls": 0, "restore_transcript": false, "restore_line": null, ` +
		`"capture_notice": false, "window_data": true, "matched_calls": 0, "eligible": false, "pre": null, ` +
		`"post": null, "end_epoch": null, "ts_epoch": ` + ptQTestEpoch(2026, 11, 30, 10, 1, 0) + `}`
	if len(qd.CompactionEvents) != 1 || pyDumps(qd.CompactionEvents[0], true, false) != wantEvent {
		t.Errorf("event:\n got %s\nwant %s", pyDumps(qd.CompactionEvents, true, false), wantEvent)
	}

	f, _ := os.Open(p)
	dev, ino, _, _ := ptQFstat(f)
	f.Close()
	data, _ := os.ReadFile(p)
	offset := len(ptQSimpleLines[0]) + len(ptQSimpleLines[1]) + len(ptQSimpleLines[2]) + 3
	from := max(0, offset-4096)
	sum := sha256.Sum256(data[from:offset])
	sig := ptQSig("Read", `{"file_path":"src\\a.py"}`)
	call := `{"id": "t1", "line": 1, "seg": 0, "ts": "2026-11-30T10:00:05.000Z", "name": "Read", "sig": "` + sig +
		`", "edit_version": 0, "test_runner": false, "read": 1, "reread": 0, "reread_unchanged": 0, "repeat": 0, ` +
		`"repeat_after_error": 0, "expand": 0, "result_line": 2, "result_ts": "2026-11-30T10:00:06.000Z", "error": 0, "shell_nonzero": 0}`
	wantCP := fmt.Sprintf(`{"idx": 3, "compactions": 0, "tool_calls": 1, "model": "claude-opus-5-5", `+
		`"first_ts": "2026-11-30T10:00:00.000Z", "last_ts": "2026-11-30T10:01:00.000Z", "cwd": "C:\\proj", `+
		`"offset": %d, "device": %s, "inode": %s, "anchor": "%s", "rec": {"pending": {}, "completed": [%s], `+
		`"seg": 0, "seg_completed": 1, "seg_issued": 1, "recent_sigs": ["%s"], "latest_sig": {"%s": %s}, `+
		`"read_versions": {"C:\\proj\\src\\a.py": 0}, "versions": {}, "boundaries": [], "open": null, `+
		`"notices": [], "hookseen": []}}`, offset, dev, ino, hex.EncodeToString(sum[:]), call, sig, sig, call)
	if got := pyDumps(qd.QualityCheckpoint, true, false); got != wantCP {
		t.Errorf("checkpoint:\n got %s\nwant %s", got, wantCP)
	}
}

var ptQRecoveryLines = func() []string {
	ts := func(i int) string { return fmt.Sprintf(`"timestamp":"2026-11-30T10:00:%02d.000Z"`, i) }
	use := func(i int, id, name, input string) string {
		return fmt.Sprintf(`{"type":"assistant",%s,"message":{"content":[{"type":"tool_use","id":"%s","name":"%s","input":%s}]}}`, ts(i), id, name, input)
	}
	res := func(i int, id, content string, isErr bool) string {
		e := ""
		if isErr {
			e = `,"is_error":true`
		}
		return fmt.Sprintf(`{"type":"user",%s,"message":{"content":[{"type":"tool_result","tool_use_id":"%s","content":%q%s}]}}`, ts(i), id, content, e)
	}
	return []string{
		fmt.Sprintf(`{"type":"user",%s,"message":{"content":"start"}}`, ts(0)),
		use(1, "b1", "Bash", `{"command":"pytest -q"}`),
		res(2, "b1", "1 failed", true),
		use(3, "b2", "Bash", `{"command":"ls"}`),
		res(4, "b2", "a.py", false),
		use(5, "r1", "Read", `{"file_path":"C:\\p\\a.py"}`),
		res(6, "r1", "x", false),
		fmt.Sprintf(`{"type":"system","subtype":"compact_boundary","uuid":"u1",%s,"compactMetadata":{"trigger":"manual","postTokens":10}}`, ts(7)),
		use(8, "b3", "Bash", `{"command":"pytest -q"}`),
		res(9, "b3", "Exit code 1\n2 failed", true),
		use(10, "r2", "Read", `{"file_path":"C:\\p\\a.py"}`),
		res(11, "r2", "x", false),
		use(12, "b4", "Bash", `{"command":"make"}`),
		res(13, "b4", "Process exited with code 2", false),
	}
}()

func TestPtQualityParseRecoveryWindows(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	p := ptQWriteLines(t, ptQRecoveryLines)
	qd, _, ok := e.parseJSONLForQuality(p, nil)
	if !ok {
		t.Fatal("hand-off")
	}
	want := `{"boundary_id": "u1", "ordinal": 1, "line": 7, "ts": "2026-11-30T10:00:07.000Z", "trigger": "manual", ` +
		`"pre_tokens": null, "post_tokens": 10, "host_version": null, "model": null, "pre_seg": 0, "pre_seg_calls": 3, ` +
		`"post_seg_calls": 3, "restore_transcript": false, "restore_line": null, "capture_notice": false, ` +
		`"window_data": true, "matched_calls": 3, "eligible": false, ` +
		`"pre": {"calls": 3, "errors": 1, "test_errors_with_edits": 0, "shell_nonzero": 0, "repeats": 0, ` +
		`"repeat_after_error": 0, "reads": 1, "rereads": 0, "rereads_unchanged": 0, "expansions": 0, ` +
		`"loop_notices": 0, "first_line": 1, "last_line": 5}, ` +
		`"post": {"calls": 3, "errors": 1, "test_errors_with_edits": 0, "shell_nonzero": 2, "repeats": 2, ` +
		`"repeat_after_error": 1, "reads": 1, "rereads": 1, "rereads_unchanged": 1, "expansions": 0, ` +
		`"loop_notices": 0, "first_line": 8, "last_line": 12}, ` +
		`"end_epoch": ` + ptQTestEpoch(2026, 11, 30, 10, 0, 13) + `, "ts_epoch": ` + ptQTestEpoch(2026, 11, 30, 10, 0, 7) + `}`
	if len(qd.CompactionEvents) != 1 || pyDumps(qd.CompactionEvents[0], true, false) != want {
		t.Errorf("event:\n got %s\nwant %s", pyDumps(qd.CompactionEvents, true, false), want)
	}
	if qd.ToolCalls != 6 || qd.TotalEntries != 14 || len(qd.Messages) != 6 || qd.SafePause {
		t.Errorf("counters %d %d %d %v", qd.ToolCalls, qd.TotalEntries, len(qd.Messages), qd.SafePause)
	}
	if qd.ContextTokens == nil || *qd.ContextTokens != pyI(10) {
		t.Errorf("context tokens %+v", qd.ContextTokens)
	}
	if len(qd.ToolResults) != 3 || qd.ToolResults[0] != (ptQToolResult{9, "b3", 20}) || qd.ToolResults[2].Size != 26 {
		t.Errorf("tool results %+v", qd.ToolResults)
	}
	fails := []bool{true, false, true}
	for i, m := range qd.ToolResultMeta {
		if v, _ := pyObjGet(m, "is_failure"); v != fails[i] {
			t.Errorf("meta %d: %s", i, pyDumps(m, true, false))
		}
	}
	if len(qd.Reads) != 1 || qd.Reads[0].Index != 10 || qd.Reads[0].Path != `C:\p\a.py` {
		t.Errorf("reads %+v", qd.Reads)
	}
}

// A resumed parse (from the checkpoint a full parse saved) gives what the
// full parse gives.
func TestPtQualityParseResume(t *testing.T) {
	for _, lines := range [][]string{ptQSimpleLines, ptQRecoveryLines} {
		e := newPtQTestEnv(t, nil)
		p := ptQWriteLines(t, lines)
		full, _, ok := e.parseJSONLForQuality(p, nil)
		if !ok || full.QualityCheckpoint == nil {
			t.Fatal("full parse")
		}
		// Through JSON, as the cache stores it.
		cp, err := pyJSONLoads(pyDumps(full.QualityCheckpoint, true, false))
		if err != nil {
			t.Fatal(err)
		}
		res, _, ok := e.parseJSONLForQuality(p, cp)
		if !ok {
			t.Fatal("resumed parse handed off")
		}
		off, _ := pyObjGet(full.QualityCheckpoint.(pyObj), "offset")
		if res.ParsedFromOffset != off.(int64) {
			t.Errorf("parsed from %d, want %v", res.ParsedFromOffset, off)
		}
		for _, pair := range [][2]any{
			{full.QualityCheckpoint, res.QualityCheckpoint}, {full.CompactionEvents, res.CompactionEvents},
			{full.Messages, res.Messages}, {full.ToolResults, res.ToolResults}, {full.Reads, res.Reads},
			{full.Compactions, res.Compactions}, {full.ToolCalls, res.ToolCalls}, {full.TotalEntries, res.TotalEntries},
			{*full.FirstTS, *res.FirstTS}, {*full.LastTS, *res.LastTS},
		} {
			if fmt.Sprintf("%#v", pair[0]) != fmt.Sprintf("%#v", pair[1]) {
				t.Errorf("resumed differs:\n full %#v\n  res %#v", pair[0], pair[1])
			}
		}
		// A changed prefix (same size) fails the anchor: a full parse again.
		data, _ := os.ReadFile(p)
		data[2] = 'T'
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		again, _, ok := e.parseJSONLForQuality(p, cp)
		if !ok || again.ParsedFromOffset != 0 {
			t.Errorf("anchor mismatch must parse from 0: %v %d", ok, again.ParsedFromOffset)
		}
	}
}

func TestPtQualityParseHandOffs(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	for name, lines := range map[string][]string{
		"invalid utf-8":     {"{\"type\":\"user\",\"message\":{\"content\":\"a\xff\"}}"},
		"non-str file_path": {`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"x","name":"Read","input":{"file_path":5}}]}}`},
		"non-str text":      {`{"type":"assistant","message":{"content":[{"type":"text","text":5}]}}`},
		"non-str timestamp": {`{"type":"user","timestamp":5,"message":{"content":"a"}}`},
	} {
		if _, _, ok := e.parseJSONLForQuality(ptQWriteLines(t, lines), nil); ok {
			t.Errorf("%s: must hand off", name)
		}
	}
	// Python skips undecodable JSON and non-dict lines; a missing file is
	// ParseFailure("unreadable"); no messages is parse_reason "no_messages".
	qd, reason, ok := e.parseJSONLForQuality(ptQWriteLines(t, []string{"not json", "[1, 2]", `{"type":"system"}`}), nil)
	if !ok || reason != "" || qd.TotalEntries != 1 || qd.ParseReason == nil || *qd.ParseReason != "no_messages" {
		t.Errorf("skips: %v %q %+v", ok, reason, qd)
	}
	if _, reason, ok := e.parseJSONLForQuality(filepath.Join(t.TempDir(), "missing.jsonl"), nil); !ok || reason != "unreadable" {
		t.Errorf("missing: %v %q", ok, reason)
	}
}

func TestPtQualityStatusTelemetry(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	lines := []string{
		`{"type":"user","timestamp":"2026-11-30T10:00:00.500Z","message":{"content":"go"}}`,
		`{"type":"assistant","timestamp":"2026-11-30T10:00:01.000Z","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":90,"cache_creation_input_tokens":5},"content":[{"type":"tool_use","id":"a1","name":"Agent","input":{"model":"haiku","description":"Search the whole repository for usages"}}]}}`,
		`{"type":"assistant","timestamp":"2026-11-30T10:00:02.000Z","message":{"usage":{"input_tokens":true,"cache_read_input_tokens":-4,"cache_creation_input_tokens":1.5},"content":[{"type":"tool_use","id":"a2","name":"Task","input":{"prompt":"Second agent"}}]}}`,
	}
	p := ptQWriteLines(t, lines)
	st, ok := e.statusTelemetry(p, nil)
	if !ok {
		t.Fatal("hand-off")
	}
	f, _ := os.Open(p)
	dev, ino, size, _ := ptQFstat(f)
	f.Close()
	data, _ := os.ReadFile(p)
	sum := sha256.Sum256(data[max(0, size-4096):size])
	agent1 := `{"model": "haiku", "description": "Search the whole rep", "start_time": "2026-11-30T10:00:01.000Z", "status": "running"}`
	agent2 := `{"model": "", "description": "Second agent", "start_time": "2026-11-30T10:00:02.000Z", "status": "running"}`
	started := int64(time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC).Unix())
	want := fmt.Sprintf(`{"offset": %d, "total_input": 107.5, "cache_read": 90, "started": %d, `+
		`"_pending": {"a1": %s, "a2": %s}, "_completed": [], "read_from": 0, "agents": [%s, %s], `+
		`"device": %s, "inode": %s, "anchor": "%s"}`, size, started, agent1, agent2, agent1, agent2, dev, ino, hex.EncodeToString(sum[:]))
	if got := pyDumps(st, true, false); got != want {
		t.Errorf("telemetry:\n got %s\nwant %s", got, want)
	}
	// Appended records are scanned from the stored offset.
	more := append(append([]string(nil), lines...),
		`{"type":"user","timestamp":"2026-11-30T10:00:03.000Z","message":{"content":[{"type":"tool_result","tool_use_id":"a1","content":"done"}]}}`)
	ptQWrite(t, p, strings.Join(more, "\n")+"\n")
	prev, _ := pyJSONLoads(pyDumps(st, true, false))
	inc, ok := e.statusTelemetry(p, prev)
	if !ok {
		t.Fatal("incremental hand-off")
	}
	full, _ := e.statusTelemetry(p, nil)
	if v, _ := pyObjGet(inc, "read_from"); v != size {
		t.Errorf("read_from %v, want %d", v, size)
	}
	for _, k := range []string{"offset", "total_input", "cache_read", "started", "_pending", "_completed", "agents", "anchor"} {
		a, _ := pyObjGet(inc, k)
		b, _ := pyObjGet(full, k)
		if pyDumps(a, true, false) != pyDumps(b, true, false) {
			t.Errorf("%s: incremental %s, full %s", k, pyDumps(a, true, false), pyDumps(b, true, false))
		}
	}
	if v, _ := pyObjGet(full, "agents"); pyDumps(v, true, false) != "["+agent2+"]" {
		t.Errorf("agents after a1 completed: %s", pyDumps(v, true, false))
	}
	// A partial last line is left for the next call.
	ptQWrite(t, p, strings.Join(more, "\n")+"\n"+`{"type":"user"`)
	part, _ := e.statusTelemetry(p, nil)
	if v, _ := pyObjGet(part, "offset"); v != size+int64(len(more[3]))+1 {
		t.Errorf("offset with a partial line %v", v)
	}
}
