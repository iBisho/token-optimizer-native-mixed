package main

// pt_lease.go: hook_runtime.LeaseLock (exclusive-create lease files with a
// hard-link publish, reclaim of expired or released leases, release by
// flipping "released":0 to 1 in place), as archive_result uses it: no
// deadline, lease 10 s, reclaim grace 0.25 s.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"time"
)

type ptLease struct {
	path           string
	acquireTimeout float64
	cohortThrottle bool
	// reclaimReleased: a lease another process released is taken over before its
	// reuse window ends (LeaseLock(reclaim_released=True), the PostCompact refresh).
	reclaimReleased bool
	nonce           string
	owner           string
	acquired        bool
	written         []byte // the metadata tryCreate wrote to owner (nobody else writes it)
	// deadline is the runner's HookDeadline.remaining when the caller passes
	// deadline=current_deadline() (the quality lease): expires_wall is then
	// time.time() + remaining() and acquire waits at most remaining().
	deadline func() float64
}

// ptLeaseDeadline is current_deadline(): the runner deadline while it has
// time left, else None (nil).
func ptLeaseDeadline(remaining func() float64) func() float64 {
	if remaining == nil || remaining() <= 0 {
		return nil
	}
	return remaining
}

func ptTokenHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newPtLease(path string, acquireTimeout float64, cohortThrottle bool) *ptLease {
	nonce := ptTokenHex(16)
	return &ptLease{path: path, acquireTimeout: acquireTimeout, cohortThrottle: cohortThrottle, nonce: nonce,
		owner: filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".candidate-"+nonce)}
}

func (l *ptLease) metadata() []byte {
	now := ptNow()
	expires := now + 10.0
	if l.deadline != nil {
		expires = ptNow() + l.deadline()
	}
	reuse := now
	if l.acquireTimeout > 0 && l.cohortThrottle {
		reuse = expires
	}
	// json.dumps(..., separators=(",", ":"), sort_keys=True)
	return []byte(`{"created_wall":` + pyFloatStr(now) + `,"expires_wall":` + pyFloatStr(expires) +
		`,"nonce":"` + l.nonce + `","pid":` + itoa(os.Getpid()) + `,"released":0,"reuse_wall":` + pyFloatStr(reuse) + `}`)
}

// tryCreate: 1 created, 0 exists, -1 storage error (True / False / None).
func (l *ptLease) tryCreate() int {
	f, err := os.OpenFile(l.owner, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return 0
		}
		return -1
	}
	published := false
	defer func() {
		if !published {
			_ = os.Remove(l.owner)
		}
	}()
	meta := l.metadata()
	if _, err := f.Write(meta); err != nil {
		f.Close()
		return -1
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		return -1
	}
	if err := os.Link(l.owner, l.path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return 0
		}
		return -1
	}
	published = true
	l.acquired = true
	l.written = meta
	return 1
}

type ptLeaseOwner struct {
	nonce                   string
	pid                     any
	released                bool
	created, expires, reuse float64
}

func ptFloatOf(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f := pyFloatOf(x)
		return f, !math.IsNaN(f)
	case string:
		return 0, false // float("...") of a str: not followed
	}
	return 0, false
}

// readOwner is _read_owner (nil = unparseable or invalid).
func (l *ptLease) readOwner() *ptLeaseOwner {
	raw, err := os.ReadFile(l.path)
	if err != nil {
		return nil
	}
	m, ok := ptParsePayload(raw)
	if !ok || len(raw) == 0 {
		return nil
	}
	nonce, ok := m["nonce"].(string)
	if !ok || nonce == "" {
		return nil
	}
	created, ok1 := ptFloatOf(m["created_wall"])
	expires, ok2 := ptFloatOf(m["expires_wall"])
	if !ok1 || !ok2 {
		return nil
	}
	reuse := created
	if rv, present := m["reuse_wall"]; present {
		r, ok := ptFloatOf(rv)
		if !ok {
			return nil
		}
		reuse = r
	}
	released := false
	switch rv := m["released"].(type) {
	case nil:
		if _, present := m["released"]; present {
			return nil
		}
	case bool:
		released = rv
	case json.Number:
		switch string(rv) {
		case "0", "0.0":
		case "1", "1.0":
			released = true
		default:
			return nil
		}
	default:
		return nil
	}
	if created <= 0 || expires < created || reuse < created || reuse > expires {
		return nil
	}
	return &ptLeaseOwner{nonce: nonce, pid: m["pid"], released: released, created: created, expires: expires, reuse: reuse}
}

// reclaimPath is _reclaim_path.
func (l *ptLease) reclaimPath(generation string, validate func(claim string) bool) bool {
	sum := sha256.Sum256([]byte(generation))
	claim := filepath.Join(filepath.Dir(l.path), "."+filepath.Base(l.path)+".reclaim-"+hex.EncodeToString(sum[:])[:32])
	if err := os.Link(l.path, claim); err != nil {
		return false
	}
	defer ptRetrySharing(func() error { return os.Remove(claim) })
	cur, err1 := os.Stat(l.path)
	claimed, err2 := os.Stat(claim)
	if err1 != nil || err2 != nil || !os.SameFile(cur, claimed) || !validate(claim) {
		return false
	}
	victim := filepath.Join(filepath.Dir(l.path), "."+filepath.Base(l.path)+".stale-"+ptTokenHex(8))
	if err := ptRetrySharing(func() error { return os.Rename(l.path, victim) }); err != nil {
		return false
	}
	ours := false
	if vs, err := os.Stat(victim); err == nil {
		ours = os.SameFile(vs, claimed)
	}
	if !ours {
		_ = ptRetrySharing(func() error { return os.Link(victim, l.path) })
	}
	_ = ptRetrySharing(func() error { return os.Remove(victim) })
	return ours
}

// ptRetrySharing is _retry_sharing_violation (PermissionError retried 50x 5 ms).
func ptRetrySharing(op func() error) error {
	var err error
	for i := 0; i < 50; i++ {
		err = op()
		if err == nil || !errors.Is(err, fs.ErrPermission) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
	return err
}

func (l *ptLease) reclaimIfExpired() bool {
	owner := l.readOwner()
	if owner == nil {
		before, err := os.Lstat(l.path)
		if err != nil {
			return false
		}
		if ptNow() <= float64(before.ModTime().UnixNano())/1e9+0.25 {
			return false
		}
		raw, err := os.ReadFile(l.path)
		if err != nil {
			return false
		}
		after, err := os.Lstat(l.path)
		if err != nil || !os.SameFile(before, after) || int64(len(raw)) != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			return false
		}
		gen := "malformed:" + ptStatGeneration(l.path, before)
		return l.reclaimPath(gen, func(claim string) bool {
			st, err := os.Lstat(claim)
			if err != nil || st.Size() != before.Size() || !st.ModTime().Equal(before.ModTime()) {
				return false
			}
			b, err := os.ReadFile(claim)
			return err == nil && bytes.Equal(b, raw)
		})
	}
	now := ptNow()
	if owner.created > now+0.25 {
		return false
	}
	if owner.released {
		samePid := false
		if n, ok := owner.pid.(json.Number); ok && string(n) == itoa(os.Getpid()) {
			samePid = true
		}
		if !samePid && now <= owner.reuse && !l.reclaimReleased {
			return false
		}
	} else if now <= owner.expires+0.25 {
		return false
	}
	return l.reclaimPath("owner:"+owner.nonce, func(claim string) bool {
		raw, err := os.ReadFile(claim)
		if err != nil {
			return false
		}
		m, ok := ptParsePayload(raw)
		if !ok {
			return false
		}
		n, _ := m["nonce"].(string)
		return n == owner.nonce
	})
}

// acquire is LeaseLock.acquire.
func (l *ptLease) acquire() bool {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o777); err != nil {
		return false
	}
	wait := l.acquireTimeout
	if l.deadline != nil {
		wait = min(wait, l.deadline())
	}
	stop := time.Now().Add(time.Duration(wait * float64(time.Second)))
	for {
		switch l.tryCreate() {
		case 1:
			return true
		case -1:
			return false
		}
		if l.reclaimIfExpired() {
			// Retry once even with a zero timeout; lost again: keep waiting.
			if r := l.tryCreate(); r != 0 {
				return r == 1
			}
		}
		if !time.Now().Before(stop) {
			return false
		}
		remaining := time.Until(stop)
		time.Sleep(min(remaining, time.Duration((0.004+mrand.Float64()*0.008)*float64(time.Second))))
	}
}

// release is LeaseLock.release.
func (l *ptLease) release() {
	if !l.acquired {
		return
	}
	defer func() {
		_ = os.Remove(l.owner)
		l.acquired = false
	}()
	// Python re-reads the owner file it wrote; its bytes are the metadata
	// tryCreate kept (only this process writes the candidate file), so the
	// nonce matches and the offset is found without a read (on Windows a
	// read of a just-written file waits for the antivirus rescan).
	marker := []byte(`"released":0`)
	off := bytes.Index(l.written, marker)
	if off < 0 {
		return
	}
	f, err := os.OpenFile(l.owner, os.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("1"), int64(off+len(marker)-1)); err == nil {
		_ = f.Sync()
	}
}
