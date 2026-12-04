package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func prrDecisionText(t *testing.T, snap string) string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(snap, "read-cache", "decisions", "*.jsonl"))
	var sb strings.Builder
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(b)
	}
	return sb.String()
}

func TestPreReadGoneFile(t *testing.T) {
	snap, home := ptSandbox(t)
	missing := filepath.Join(home, "never-there.txt")
	real, _ := ptResolveExisting(missing)

	// A file that never existed and has no ledger entry: native, nothing written.
	if _, _, native := prrRun(t, prrPayload("g1", "t1", missing, "")); !native {
		t.Fatalf("missing file: handed off (%s)", prrWhy)
	}
	if row := prrStoreRow(t, snap, "g1", "SELECT count(*) FROM file_reads"); row == nil || row[0] != int64(0) {
		t.Fatalf("a missing file left a ledger row: %v", row)
	}
	if strings.Contains(prrDecisionText(t, snap), "file_deleted") {
		t.Fatal("a missing file without an entry logged file_deleted")
	}

	// A file read once and then deleted: the entry goes, "file_deleted" is logged.
	gone := filepath.Join(home, "gone.txt")
	write(t, gone, "soon deleted\n")
	goneReal, _ := ptResolveExisting(gone)
	if _, _, native := prrRun(t, prrPayload("g1", "t2", gone, "")); !native {
		t.Fatalf("first read: handed off (%s)", prrWhy)
	}
	if row := prrStoreRow(t, snap, "g1", "SELECT count(*) FROM file_reads WHERE file_path = ?", goneReal); row == nil || row[0] != int64(1) {
		t.Fatalf("no ledger row after the first read: %v", row)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	// the same tool_use_id is still a duplicate, even though the file is gone
	if _, _, native := prrRun(t, prrPayload("g1", "t2", gone, "")); !native {
		t.Fatalf("duplicate of a deleted file: handed off (%s)", prrWhy)
	}
	if row := prrStoreRow(t, snap, "g1", "SELECT count(*) FROM file_reads WHERE file_path = ?", goneReal); row == nil || row[0] != int64(1) {
		t.Fatalf("a duplicate call deleted the entry: %v", row)
	}
	if _, _, native := prrRun(t, prrPayload("g1", "t3", gone, "")); !native {
		t.Fatalf("deleted file: handed off (%s)", prrWhy)
	}
	if row := prrStoreRow(t, snap, "g1", "SELECT count(*) FROM file_reads WHERE file_path = ?", goneReal); row == nil || row[0] != int64(0) {
		t.Fatalf("the entry of a deleted file survived: %v", row)
	}
	text := prrDecisionText(t, snap)
	if n := strings.Count(text, `"reason_code": "file_deleted"`); n != 1 {
		t.Fatalf("file_deleted logged %d times:\n%s", n, text)
	}
	_ = real
}
