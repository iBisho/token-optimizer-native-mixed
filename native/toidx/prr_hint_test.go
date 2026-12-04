package main

import (
	"path/filepath"
	"testing"
	"time"
)

// prrSeedHint inserts a hint_serves row the way the spool drain does.
func prrSeedHint(t *testing.T, snap, sid, path string, servedAt float64) {
	t.Helper()
	s := newPtStore(snap, sid)
	defer s.close()
	db, err := s.connect()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.exec("INSERT INTO hint_serves (file_path, served_at, credited) VALUES (?, ?, 0)", path, servedAt); err != nil {
		t.Fatal(err)
	}
	if err := db.commit(); err != nil {
		t.Fatal(err)
	}
}

func prrHintRows(t *testing.T, snap, sid string) [][]any {
	t.Helper()
	db, ok := pyConnectRO(filepath.Join(snap, "session-store", sid+".db"), time.Second)
	if !ok {
		t.Fatalf("no store for %s", sid)
	}
	defer db.close()
	rows, err := db.query("SELECT file_path, credited FROM hint_serves ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestPreReadHintFollow(t *testing.T) {
	snap, home := ptSandbox(t)
	prrPricingSandbox(t, "opus")
	hinted := filepath.Join(home, "hinted.txt")
	other := filepath.Join(home, "other.txt")
	stale := filepath.Join(home, "stale.txt")
	write(t, hinted, "hinted file\n")
	write(t, other, "other file\n")
	write(t, stale, "stale file\n")
	hintedReal, _ := ptResolveExisting(hinted)
	staleReal, _ := ptResolveExisting(stale)
	now := ptNow()
	prrSeedHint(t, snap, "sh1", hintedReal, now-60)
	prrSeedHint(t, snap, "sh1", staleReal, now-5*60*60) // older than 4 hours: never credited

	// A read of a file no hint names stays native and leaves the hint alone.
	if _, _, native := prrRun(t, prrPayload("sh1", "t1", other, "")); !native {
		t.Fatalf("other file: handed off (%s)", prrWhy)
	}
	if rows := prrHintRows(t, snap, "sh1"); rows[0][1] != int64(0) || rows[1][1] != int64(0) {
		t.Fatalf("hint rows after an unrelated read: %v", rows)
	}
	if rows := prrSavingsRows(t, snap); len(rows) != 0 {
		t.Fatalf("savings rows after an unrelated read: %v", rows)
	}
	// A read past the 4 h window is not a follow either.
	if _, _, native := prrRun(t, prrPayload("sh1", "t2", stale, "")); !native {
		t.Fatalf("stale hint: handed off (%s)", prrWhy)
	}
	if rows := prrHintRows(t, snap, "sh1"); rows[1][1] != int64(0) {
		t.Fatalf("stale hint credited: %v", rows)
	}
	// The hinted file: credited once, one savings row of 5000 tokens.
	if _, _, native := prrRun(t, prrPayload("sh1", "t3", hinted, "")); !native {
		t.Fatalf("hinted file: handed off (%s)", prrWhy)
	}
	if rows := prrHintRows(t, snap, "sh1"); rows[0][1] != int64(1) || rows[1][1] != int64(0) {
		t.Fatalf("hint rows after the follow: %v", rows)
	}
	rows := prrSavingsRows(t, snap)
	if len(rows) != 1 || rows[0][0] != "hint_followed" || rows[0][1] != int64(5000) || rows[0][3] != "sh1" ||
		rows[0][4] != "hint->read: hinted.txt" || rows[0][5] != "opus" || rows[0][7] != "local" {
		t.Fatalf("savings rows: %v", rows)
	}
	// Reading it again credits nothing more.
	if _, _, native := prrRun(t, prrPayload("sh1", "t4", hinted, "")); !native {
		t.Fatalf("second read: handed off (%s)", prrWhy)
	}
	if rows := prrSavingsRows(t, snap); len(rows) != 1 {
		t.Fatalf("second read logged again: %v", rows)
	}
	// The ledger row the read leaves is the ordinary one.
	if row := prrStoreRow(t, snap, "sh1", "SELECT read_count FROM file_reads WHERE file_path = ?", hintedReal); row == nil || row[0] != int64(2) {
		t.Fatalf("ledger row: %v", row)
	}
}

func TestPreReadHintFollowNeedsPricing(t *testing.T) {
	snap, home := ptSandbox(t)
	prrPricingSandbox(t, "opus")
	t.Setenv("CLAUDE_MODEL", "") // no model: the savings row cannot be priced here
	hinted := filepath.Join(home, "hinted.txt")
	write(t, hinted, "hinted file\n")
	real, _ := ptResolveExisting(hinted)
	prrSeedHint(t, snap, "sh2", real, ptNow()-10)
	if _, _, native := prrRun(t, prrPayload("sh2", "t1", hinted, "")); native || prrWhy != "savings_model" {
		t.Fatalf("native=%v why=%q, want a hand-off for the unpriced row", native, prrWhy)
	}
	if rows := prrHintRows(t, snap, "sh2"); rows[0][1] != int64(0) {
		t.Fatalf("a handed-off read credited the hint: %v", rows)
	}
}
