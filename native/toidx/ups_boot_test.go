package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func upsBootPayload(sid, tp string) []byte {
	return []byte(`{"prompt": "run it", "session_id": "` + sid + `", "transcript_path": ` + pyDumps(tp, true, false) + `}`)
}

// A session with no cache file: the --warn call bootstraps it natively.
func TestUPSBootstrapMissingCache(t *testing.T) {
	b := newUPSBox(t)
	sid := "99999999-aaaa-bbbb-cccc-dddddddddddd"
	tp, cache := b.shortSession(t, sid, time.Minute, time.Hour)
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if !upsNativeTo(upsBootPayload(sid, tp), time.Now(), &out, &errb) {
		t.Fatalf("a missing cache handed off: %s", upsHandOffReason("?"))
	}
	data, err := os.ReadFile(cache)
	if err != nil {
		t.Fatalf("bootstrap wrote no cache: %v", err)
	}
	if !strings.Contains(string(data), `"total_messages": 2`) || !strings.Contains(string(data), `"session_file": "`+sid+`.jsonl"`) {
		t.Errorf("cache content %s", data)
	}
	if _, err := os.Stat(filepath.Join(b.cacheDir, ".quality-cache-throttle-"+sid)); err != nil {
		t.Errorf("throttle marker missing: %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("a short healthy session prints nothing: %q", out.String())
	}
	// The cache exists now: the recovery run never writes its once marker.
	if _, err := os.Stat(filepath.Join(b.cacheDir, "once-quality-cache-force-"+sid+".json")); err == nil {
		t.Error("the recovery marker must not be written when the --warn call bootstrapped")
	}
}

// A lease that stays busy for the whole bootstrap wait: nothing is written,
// no marker is claimed, and the hook still answers natively.
func TestUPSBootstrapLeaseBusy(t *testing.T) {
	b := newUPSBox(t)
	sid := "88888888-aaaa-bbbb-cccc-dddddddddddd"
	tp, cache := b.shortSession(t, sid, time.Minute, time.Hour)
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOKEN_OPTIMIZER_QUALITY_BOOTSTRAP_LOCK_TIMEOUT", "0.05")
	holder := newPtLease(strings.TrimSuffix(cache, ".json")+".qlease", 0.05, true)
	if !holder.acquire() {
		t.Fatal("test lease not acquired")
	}
	defer holder.release()
	var out, errb bytes.Buffer
	if !upsNativeTo(upsBootPayload(sid, tp), time.Now(), &out, &errb) {
		t.Fatalf("handed off: %s", upsHandOffReason("?"))
	}
	if _, err := os.Stat(cache); err == nil {
		t.Error("a busy lease must write no cache")
	}
	if _, err := os.Stat(filepath.Join(b.cacheDir, "once-quality-cache-force-"+sid+".json")); err == nil {
		t.Error("the recovery marker is written only after a score")
	}
}

// A transcript that does not exist: quality_cache returns None, nothing is
// printed or written, and the hook is answered natively.
func TestUPSMissingTranscript(t *testing.T) {
	b := newUPSBox(t)
	sid := "77777777-aaaa-bbbb-cccc-dddddddddddd"
	tp := filepath.Join(b.claude, "projects", "proj", sid+".jsonl")
	var out, errb bytes.Buffer
	if !upsNativeTo(upsBootPayload(sid, tp), time.Now(), &out, &errb) {
		t.Fatalf("handed off: %s", upsHandOffReason("?"))
	}
	if out.Len() != 0 {
		t.Errorf("printed %q", out.String())
	}
	entries, _ := os.ReadDir(b.cacheDir)
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), "quality-cache-") || strings.HasPrefix(en.Name(), "once-") {
			t.Errorf("unexpected file %s", en.Name())
		}
	}
}
