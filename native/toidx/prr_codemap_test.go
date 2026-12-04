package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func prrWritePending(t *testing.T, snap, text string) string {
	t.Helper()
	dir := filepath.Join(snap, "codemap")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "pending.json")
	write(t, p, text)
	return p
}

func prrSeedCodemapEvent(t *testing.T, snap string) {
	t.Helper()
	db, err := pyConnect(filepath.Join(snap, "trends.db"), time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	if err := db.script(prrCodemapSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.exec("INSERT INTO codemap_events (id, timestamp, ts_epoch, session_id, kind, status) VALUES (7, 't', 1.0, 's', 'lookup', 'pending')"); err != nil {
		t.Fatal(err)
	}
	if err := db.commit(); err != nil {
		t.Fatal(err)
	}
}

func TestPreReadCodemapNote(t *testing.T) {
	snap, home := ptSandbox(t)
	file := filepath.Join(home, "notes.txt")
	write(t, file, "line one\nline two\n")
	real, _ := ptResolveExisting(file)
	other := filepath.Join(home, "other.txt")
	write(t, other, "x\n")
	until := strconv.FormatFloat(ptNow()+600, 'f', 3, 64)
	covered := `{"paths":{` + pyDumps(real, true, false) + `:[7,9]},"until":` + until + `}`
	prrSeedCodemapEvent(t, snap)

	// a Read of a covered file inside the window: two reads rows, reads_after + 1
	pending := prrWritePending(t, snap, covered)
	if _, _, native := prrRun(t, prrPayload("cm1", "t1", file, "")); !native {
		t.Fatalf("covered read: handed off (%s)", prrWhy)
	}
	db, ok := pyConnectRO(filepath.Join(snap, "trends.db"), time.Second)
	if !ok {
		t.Fatal("no trends.db")
	}
	rows, err := db.query("SELECT event_id, path FROM codemap_reads ORDER BY rowid")
	if err != nil || len(rows) != 2 || rows[0][0] != int64(7) || rows[1][0] != int64(9) || rows[0][1] != real {
		t.Fatalf("codemap_reads: %v (%v)", rows, err)
	}
	if row, _ := db.queryRow("SELECT reads_after FROM codemap_events WHERE id = 7"); row == nil || row[0] != int64(1) {
		t.Fatalf("reads_after: %v", row)
	}
	db.close()
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("a live pending file must stay: %v", err)
	}

	// a file no lookup covered: nothing written, the file stays
	if _, _, native := prrRun(t, prrPayload("cm1", "t2", other, "")); !native {
		t.Fatalf("other file: handed off (%s)", prrWhy)
	}
	db, _ = pyConnectRO(filepath.Join(snap, "trends.db"), time.Second)
	if rows, _ := db.query("SELECT count(*) FROM codemap_reads"); rows[0][0] != int64(2) {
		t.Fatalf("codemap_reads grew: %v", rows)
	}
	db.close()

	// a window that closed: the next Read of anything deletes the file
	prrWritePending(t, snap, `{"paths":{},"until":1000}`)
	if _, _, native := prrRun(t, prrPayload("cm1", "t3", other, "")); !native {
		t.Fatalf("expired: handed off (%s)", prrWhy)
	}
	if _, err := os.Stat(pending); err == nil {
		t.Fatal("an expired pending file survived")
	}
	// no "until" counts as expired
	prrWritePending(t, snap, `{"paths":{"x":[1]}}`)
	prrRun(t, prrPayload("cm1", "t4", other, ""))
	if _, err := os.Stat(pending); err == nil {
		t.Fatal("a pending file without a window survived")
	}
	// what Python treats as empty or swallows: native, nothing happens
	for _, text := range []string{`{}`, `[1]`, `not json`, `{"paths":[1],"until":` + until + `}`, `{"paths":{},"until":[1]}`} {
		prrWritePending(t, snap, text)
		if _, _, native := prrRun(t, prrPayload("cm1", "t5", other, "")); !native {
			t.Errorf("pending %q: handed off (%s)", text, prrWhy)
		}
		if _, err := os.Stat(pending); err != nil {
			t.Errorf("pending %q was deleted", text)
		}
	}
	// shapes this port does not follow
	for _, text := range []string{`{"paths":{"x":[1]},"until":"9e99"}`, "\xef\xbb\xbf{\"until\":1}",
		`{"paths":{` + pyDumps(real, true, false) + `:"12"},"until":` + until + `}`,
		`{"paths":{` + pyDumps(real, true, false) + `:[1.5]},"until":` + until + `}`} {
		prrWritePending(t, snap, text)
		if _, _, native := prrRun(t, prrPayload("cm1", "t6", file, "")); native || prrWhy != "codemap_pending" {
			t.Errorf("pending %q: native=%v why=%q", text, native, prrWhy)
		}
	}
}
