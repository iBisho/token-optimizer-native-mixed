package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUPSColdGuardWarn(t *testing.T) {
	b := newUPSBox(t)
	prices, err := os.ReadFile(filepath.Join("..", "..", "skills", "token-optimizer", "pricing", "prices.json"))
	if err != nil {
		t.Skip("no bundled prices.json")
	}
	if err := os.MkdirAll(filepath.Join(b.plugin, "skills", "token-optimizer", "pricing"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.plugin, "skills", "token-optimizer", "pricing", "prices.json"), prices, 0o666); err != nil {
		t.Fatal(err)
	}
	e, _ := ptQualityEnvLive(time.Now())
	dbPath := ptQSeedTrends(t, e)
	sid := "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb"
	tp := filepath.Join(b.claude, "projects", "proj", sid+".jsonl")
	old := time.Now().Add(-3*time.Hour - 7*time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
	row := `{"type": "assistant", "timestamp": "` + old + `", "message": {"model": "claude-opus-5-5", "usage": ` +
		`{"input_tokens": 10, "cache_read_input_tokens": 500000, "cache_creation_input_tokens": 0, "output_tokens": 5}}}` + "\n"
	if err := os.WriteFile(tp, []byte(row), 0o666); err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"prompt": "hello there", "session_id": sid, "transcript_path": tp}
	now := time.Now()
	w := e.upsColdGuard(in, now)
	if w == nil {
		t.Fatal("a cold big session warns")
	}
	// 500,010 tokens at opus_5_5's 5m write ($5) = $2.50.
	want := "Token Optimizer: cache went cold (idle 3h 7m). This message re-reads 500K tokens at write price, " +
		"about $2.50 at API rates. To be asked first next time: measure.py cold-guard set ask"
	if w.text != want {
		t.Fatalf("text %q\nwant %q", w.text, want)
	}
	r := &ptRun{snap: b.snap, stdout: io.Discard, stderr: io.Discard}
	out := w.run(r)
	if out != `{"systemMessage": "`+want+`"}`+"\n" {
		t.Fatalf("output %q", out)
	}
	raw, err := os.ReadFile(upsColdMarkerPath(w.dir, sid))
	if err != nil || !strings.HasPrefix(string(raw), `{"gap_key":"`+old+`","told_at":`) ||
		!strings.Contains(string(raw), `,"kind":"warn","context":500010,"model":"claude-opus-5-5","ttl":"5m","session_id":"`+sid+`","project_id":"`) {
		t.Fatalf("marker %q %v", raw, err)
	}
	db, _ := pyConnectRO(dbPath, time.Second)
	defer db.close()
	row2, err := db.queryRow("SELECT feature, detail, tier, session_id, original_tokens FROM compression_events")
	if err != nil || row2 == nil || row2[0] != "cold_guard" || row2[1] != "warn" || row2[2] != "estimated" || row2[3] != sid || row2[4] != int64(0) {
		t.Fatalf("event %v %v", row2, err)
	}
	// The same idle gap is told once; a racing second hook publishes nothing.
	if e.upsColdGuard(in, now) != nil {
		t.Error("the gap was told already")
	}
	if w.run(r) != "" {
		t.Error("a second publish of the same gap must stay silent")
	}
	// The event's first redaction wrote the status file, as Python's does.
	if _, err := os.Stat(filepath.Join(b.claude, "token-optimizer", "redact-patterns-status.json")); err != nil {
		t.Errorf("redact-patterns-status.json: %v", err)
	}
	// The ask mode captures a checkpoint in a worker: Python's.
	t.Setenv("TOKEN_OPTIMIZER_COLD_GUARD", "ask")
	if err := os.Remove(upsColdMarkerPath(w.dir, sid)); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("ask mode must hand off")
			}
		}()
		e.upsColdGuard(in, now)
	}()
}

func TestUPSCommas(t *testing.T) {
	for in, want := range map[string]string{"500": "500", "1234": "1,234", "1234567.50": "1,234,567.50", "2.50": "2.50", "-1234.5": "-1,234.5"} {
		if got := upsCommas(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}
