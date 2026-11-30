package main

// pt_store.go: session_store.SessionStore and _measure/session_store_spool
// (the per-session SQLite store and its durable event queue), as the
// PostToolUse handlers use them. Schema text, pragmas, transaction shapes,
// spool file names and JSON bytes are Python's (see posttool-spec.md, 2.2/2.3).

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const ptSchemaSQL = `
CREATE TABLE IF NOT EXISTS file_reads (
    file_path TEXT PRIMARY KEY,
    mtime_ns INTEGER NOT NULL,
    size_bytes INTEGER NOT NULL,
    ranges_seen TEXT NOT NULL DEFAULT '[]',
    tokens_est INTEGER NOT NULL DEFAULT 0,
    read_count INTEGER NOT NULL DEFAULT 1,
    content_hash TEXT,
    last_access REAL NOT NULL,
    last_replacement_fingerprint TEXT DEFAULT '',
    last_replacement_type TEXT DEFAULT '',
    repeat_replacement_count INTEGER DEFAULT 0,
    last_structure_reason TEXT DEFAULT '',
    last_structure_confidence REAL DEFAULT 0.0,
    last_tool_use_id TEXT DEFAULT '', delta_debit_tokens INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_file_reads_last_access ON file_reads(last_access DESC);
CREATE TABLE IF NOT EXISTS tool_outputs (
    tool_use_id TEXT PRIMARY KEY,
    tool_name TEXT NOT NULL,
    tool_type TEXT NOT NULL,
    command_or_path TEXT,
    output_hash TEXT NOT NULL,
    output_chars INTEGER NOT NULL,
    output_tokens_est INTEGER NOT NULL,
    compressed_preview TEXT,
    timestamp REAL NOT NULL,
    source_file_path TEXT,
    language TEXT,
    archived_from TEXT,
    output_text TEXT,
    truncated INTEGER,
    index_truncated INTEGER
);

CREATE TABLE IF NOT EXISTS command_outputs (
    command_hash TEXT PRIMARY KEY,
    command_text TEXT NOT NULL,
    output_hash TEXT NOT NULL,
    output_chars INTEGER NOT NULL,
    compressed_output TEXT,
    timestamp REAL NOT NULL
);

CREATE TABLE IF NOT EXISTS command_run_streaks (
    command_hash TEXT PRIMARY KEY,
    command_text TEXT NOT NULL,
    output_hash TEXT NOT NULL,
    streak INTEGER NOT NULL,
    nudged_streak INTEGER,
    last_ts REAL NOT NULL,
    fail_streak INTEGER NOT NULL DEFAULT 0,
    fail_nudged_streak INTEGER,
    inline_run_count INTEGER NOT NULL DEFAULT 0,
    inline_nudged_count INTEGER
);

CREATE TABLE IF NOT EXISTS cached_content (
    file_path TEXT PRIMARY KEY,
    content TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    cached_at REAL NOT NULL
);

CREATE TABLE IF NOT EXISTS session_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS context_intel_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tool_name TEXT NOT NULL,
    tool_use_id TEXT NOT NULL,
    summary TEXT NOT NULL,
    output_chars INTEGER NOT NULL,
    timestamp REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_intel_timestamp ON context_intel_events(timestamp DESC); CREATE INDEX IF NOT EXISTS idx_intel_tool_use ON context_intel_events(tool_use_id);
CREATE TABLE IF NOT EXISTS activity_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tool_name TEXT NOT NULL,
    tool_bucket TEXT NOT NULL,
    has_error INTEGER NOT NULL DEFAULT 0,
    timestamp REAL NOT NULL
);

CREATE TABLE IF NOT EXISTS hint_serves (
    file_path TEXT PRIMARY KEY,
    served_at REAL NOT NULL,
    credited INTEGER NOT NULL DEFAULT 0
);

`

const ptFTSCreate = `CREATE VIRTUAL TABLE IF NOT EXISTS tool_outputs_fts USING fts5(
                   tool_use_id UNINDEXED,
                   tool_name,
                   command_or_path,
                   source_file_path,
                   language,
                   archived_from,
                   output_text,
                   content='tool_outputs',
                   content_rowid='rowid',
                   tokenize='porter unicode61'
               )`

const ptFTSTriggerAI = `CREATE TRIGGER IF NOT EXISTS tool_outputs_ai
               AFTER INSERT ON tool_outputs BEGIN
                 INSERT INTO tool_outputs_fts(
                     rowid, tool_use_id, tool_name, command_or_path,
                     source_file_path, language, archived_from, output_text)
                 VALUES (
                     new.rowid, new.tool_use_id, new.tool_name, new.command_or_path,
                     new.source_file_path, new.language, new.archived_from, new.output_text);
               END`

const ptFTSTriggerAD = `CREATE TRIGGER IF NOT EXISTS tool_outputs_ad
               AFTER DELETE ON tool_outputs BEGIN
                 INSERT INTO tool_outputs_fts(
                     tool_outputs_fts, rowid, tool_use_id, tool_name, command_or_path,
                     source_file_path, language, archived_from, output_text)
                 VALUES (
                     'delete', old.rowid, old.tool_use_id, old.tool_name, old.command_or_path,
                     old.source_file_path, old.language, old.archived_from, old.output_text);
               END`

const ptFTSTriggerAU = `CREATE TRIGGER IF NOT EXISTS tool_outputs_au
               AFTER UPDATE ON tool_outputs BEGIN
                 INSERT INTO tool_outputs_fts(
                     tool_outputs_fts, rowid, tool_use_id, tool_name, command_or_path,
                     source_file_path, language, archived_from, output_text)
                 VALUES (
                     'delete', old.rowid, old.tool_use_id, old.tool_name, old.command_or_path,
                     old.source_file_path, old.language, old.archived_from, old.output_text);
                 INSERT INTO tool_outputs_fts(
                     rowid, tool_use_id, tool_name, command_or_path,
                     source_file_path, language, archived_from, output_text)
                 VALUES (
                     new.rowid, new.tool_use_id, new.tool_name, new.command_or_path,
                     new.source_file_path, new.language, new.archived_from, new.output_text);
               END`

const ptMaxDBSize = 50 * 1024 * 1024

// Per-process caches, as Python's class attributes.
var (
	ptFTS5Available *bool // SessionStore._fts5_available (nil = unknown)
	ptCapWarned     bool  // SessionStore._cap_warned
)

// ptSessionIDOK is session_store._sanitize_session_id's acceptance test.
func ptSessionIDOK(sid string) bool {
	if sid == "" {
		return false
	}
	for i := 0; i < len(sid); i++ {
		c := sid[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// ptStore is one SessionStore instance.
type ptStore struct {
	sid      string
	storeDir string
	dbPath   string
	db       *pyDB
	guard    *os.File
	busyMS   int
	// the .pending file enqueue just wrote, handed to the drain that follows
	justWritten     []byte
	justWrittenPath string
}

// newPtStore is SessionStore(sid) for a valid sid (callers hand off before
// an invalid one would make Python open a random fallback store).
func newPtStore(snap, sid string) *ptStore {
	dir := filepath.Join(snap, "session-store")
	return &ptStore{sid: sid, storeDir: dir, dbPath: filepath.Join(dir, sid+".db"), busyMS: 50}
}

// pyMkdir is Path.mkdir(parents=True, exist_ok=True, mode=mode): parents get
// the default mode, the leaf gets mode (umask applies to both).
func pyMkdir(dir string, mode os.FileMode) error {
	if st, err := os.Stat(dir); err == nil {
		if st.IsDir() {
			return nil
		}
		return &fs.PathError{Op: "mkdir", Path: dir, Err: fs.ErrExist}
	}
	if parent := filepath.Dir(dir); parent != dir {
		if err := os.MkdirAll(parent, 0o777); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, mode); err != nil && !isDirFollow(dir) {
		return err
	}
	return nil
}

func (s *ptStore) connect() (*pyDB, error) {
	if s.db != nil {
		return s.db, nil
	}
	if err := pyMkdir(s.storeDir, 0o700); err != nil {
		return nil, &pyDBError{class: "OSError", msg: err.Error(), err: err}
	}
	timeout := time.Duration(max(50, s.busyMS)) * time.Millisecond
	guard, err := ptOpenGuard(s.dbPath, timeout)
	if err != nil {
		return nil, err
	}
	db, err := pyConnect(s.dbPath, timeout, true)
	if err != nil {
		if guard != nil {
			guard.Close()
		}
		return nil, err
	}
	s.db, s.guard = db, guard
	if err := s.initConn(); err != nil {
		s.close()
		return nil, err
	}
	return s.db, nil
}

func (s *ptStore) initConn() error {
	db := s.db
	if _, err := db.query("PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	if _, err := db.query("PRAGMA busy_timeout=" + strconv.Itoa(s.busyMS)); err != nil {
		return err
	}
	if _, err := db.exec("PRAGMA synchronous=NORMAL"); err != nil {
		return err
	}
	for _, p := range []string{s.dbPath, strings.TrimSuffix(s.dbPath, ".db") + ".db-wal", strings.TrimSuffix(s.dbPath, ".db") + ".db-shm"} {
		_ = os.Chmod(p, 0o600)
	}
	return s.initSchema()
}

func (s *ptStore) initSchema() error {
	db := s.db
	if err := db.script(ptSchemaSQL); err != nil {
		return err
	}
	prior, hasPrior := s.readSchemaVersion()
	s.ensureColumns("tool_outputs", [][2]string{{"source_file_path", "TEXT"}, {"language", "TEXT"},
		{"archived_from", "TEXT"}, {"output_text", "TEXT"}, {"truncated", "INTEGER"}, {"index_truncated", "INTEGER"}})
	s.ensureColumns("file_reads", [][2]string{{"last_tool_use_id", "TEXT DEFAULT ''"},
		{"delta_debit_tokens", "INTEGER NOT NULL DEFAULT 0"}})
	s.ensureColumns("command_run_streaks", [][2]string{{"fail_streak", "INTEGER NOT NULL DEFAULT 0"},
		{"fail_nudged_streak", "INTEGER"}, {"inline_run_count", "INTEGER NOT NULL DEFAULT 0"},
		{"inline_nudged_count", "INTEGER"}})
	s.ensureColumns("command_outputs", [][2]string{{"last_tool_use_id", "TEXT DEFAULT ''"}})
	if err := s.ensureFTS(prior, hasPrior); err != nil {
		return err
	}
	if _, err := db.exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", "_schema_version", "2"); err != nil {
		return err
	}
	return db.commit()
}

// readSchemaVersion is _read_schema_version: (version, true) or (0, false)
// for None.
func (s *ptStore) readSchemaVersion() (int64, bool) {
	row, err := s.db.queryRow("SELECT value FROM session_meta WHERE key = '_schema_version'")
	if err != nil || row == nil {
		return 0, false
	}
	switch v := row[0].(type) {
	case int64:
		return v, true
	case string:
		if n, ok := pyParseIntStr(v); ok {
			return n, true
		}
	case float64:
		if n, ok := pyColInt(v); ok {
			return n, true
		}
	}
	return 0, false
}

// ensureColumns is the PRAGMA table_info + ALTER TABLE ADD COLUMN migration
// (DDL: autocommit; errors swallowed as in Python).
func (s *ptStore) ensureColumns(table string, cols [][2]string) {
	rows, err := s.db.query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return
	}
	have := map[string]bool{}
	for _, r := range rows {
		if name, ok := r[1].(string); ok {
			have[name] = true
		}
	}
	for _, c := range cols {
		if !have[c[0]] {
			_, _ = s.db.exec("ALTER TABLE " + table + " ADD COLUMN " + c[0] + " " + c[1])
		}
	}
}

func ptIsRealFTSAbsence(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "no such module") || strings.Contains(m, "unknown tokenizer") ||
		strings.Contains(m, "no such tokenizer") || strings.Contains(m, "no such fts5")
}

// ensureFTS is _ensure_fts5_index.
func (s *ptStore) ensureFTS(prior int64, hasPrior bool) error {
	db := s.db
	if ptFTS5Available != nil && !*ptFTS5Available {
		return nil
	}
	if ptFTS5Available == nil {
		// Python probes with CREATE VIRTUAL TABLE _fts5_probe + DROP; this
		// build registers fts5 on every store connection (pyConnect withFTS),
		// so the probe would always succeed and leaves no row or schema
		// behind. A busy database fails the statements below instead, with
		// the same outcome (the index is left for a later call).
		t := true
		ptFTS5Available = &t
	}
	needsBackfill := !hasPrior || prior < 2
	run := func() error {
		if needsBackfill {
			for _, st := range []string{"DROP TRIGGER IF EXISTS tool_outputs_ai", "DROP TRIGGER IF EXISTS tool_outputs_ad",
				"DROP TRIGGER IF EXISTS tool_outputs_au", "DROP TABLE IF EXISTS tool_outputs_fts"} {
				if _, err := db.exec(st); err != nil {
					return err
				}
			}
		}
		for _, st := range []string{ptFTSCreate, ptFTSTriggerAI, ptFTSTriggerAD, ptFTSTriggerAU} {
			if _, err := db.exec(st); err != nil {
				return err
			}
		}
		if needsBackfill {
			if _, err := db.exec("INSERT INTO tool_outputs_fts(tool_outputs_fts) VALUES('rebuild')"); err != nil {
				return err
			}
		}
		return nil
	}
	if err := run(); err != nil {
		if !isOperational(err) {
			return err
		}
		if ptIsRealFTSAbsence(err) {
			f := false
			ptFTS5Available = &f
		}
	}
	return nil
}

func (s *ptStore) close() {
	if s.db != nil {
		s.db.close()
		s.db = nil
		if s.guard != nil {
			s.guard.Close()
			s.guard = nil
		}
	}
}

// overSizeCap is _is_over_size_cap.
func (s *ptStore) overSizeCap() bool {
	st, err := os.Stat(s.dbPath)
	if err != nil {
		return false
	}
	over := st.Size() > ptMaxDBSize
	if over && !ptCapWarned {
		ptCapWarned = true
		fmt.Fprintln(os.Stderr, "[Session Store] 50MB cap reached, new writes paused for this session")
	}
	return over
}

// getMeta is get_meta(key): (value, true) or ("", false) for None.
func (s *ptStore) getMeta(key string) (any, bool, error) {
	db, err := s.connect()
	if err != nil {
		return nil, false, err
	}
	row, err := db.queryRow("SELECT value FROM session_meta WHERE key = ?", key)
	if err != nil || row == nil {
		return nil, false, err
	}
	return row[0], true, nil
}

// ---- spool ---------------------------------------------------------------------

// ptUUID4Hex is uuid.uuid4().hex.
func ptUUID4Hex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return hex.EncodeToString(b[:])
}

// ptNow is time.time().
func ptNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// enqueue is session_store_spool.enqueue(store, data): data is the record
// without "id" (key order as Python builds it).
func (s *ptStore) enqueue(data pyObj) error {
	err := s.enqueueInner(data)
	var pe *fs.PathError
	var le *os.LinkError
	if err != nil && (errors.As(err, &pe) || errors.As(err, &le)) {
		fmt.Fprintln(os.Stderr, "[Session Store] Tracking queue I/O failed: "+err.Error())
	}
	return err
}

func (s *ptStore) enqueueInner(data pyObj) error {
	dir := filepath.Join(s.storeDir, s.sid+".spool")
	if err := pyMkdir(dir, 0o700); err != nil {
		return err
	}
	id := ptUUID4Hex()
	tmp := filepath.Join(dir, id+"."+strconv.Itoa(os.Getpid())+".writing")
	pending := filepath.Join(dir, id+".pending")
	rec := append(append(pyObj(nil), data...), pyKV{"id", id})
	payload := pyDumps(rec, false, false)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte(payload)); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, pending)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// drain reads this file back; it gets the bytes just written instead
	// (the name is a fresh uuid nobody else writes; on Windows a read of a
	// just-written file waits for the antivirus rescan).
	s.justWritten, s.justWrittenPath = []byte(payload), pending
	db, err := s.connect()
	if err == nil {
		err = s.drain(db)
	}
	s.justWritten, s.justWrittenPath = nil, ""
	if err != nil && isOperational(err) {
		s.close()
		if !isLockedOrBusy(err) {
			return err
		}
		return nil
	}
	return err
}

// pyArg turns a decoded JSON value into what Python's sqlite3 binds.
func pyArg(v any) (any, bool) {
	switch x := v.(type) {
	case nil, string, bool:
		return x, true
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				return nil, false // OverflowError in Python
			}
			return n, true
		}
		return pyFloatOf(x), true
	}
	return nil, false // a list/dict cannot be bound
}

// errPyTypeValue stands for the (OSError, ValueError, KeyError, TypeError)
// family drain catches per event.
var errPyTypeValue = errors.New("python ValueError/KeyError/TypeError")

// drain is session_store_spool.drain(store, conn) with its defaults.
func (s *ptStore) drain(db *pyDB) error {
	if db.inTransaction() {
		return nil
	}
	dir := filepath.Join(s.storeDir, s.sid+".spool")
	if !isDirFollow(dir) {
		return nil
	}
	deadline := time.Now().Add(100 * time.Millisecond)
	var paths []string
	if d, err := os.Open(dir); err == nil {
		entries, rerr := d.ReadDir(-1) // directory order, as os.scandir
		d.Close()
		if rerr != nil && len(entries) == 0 {
			return rerr
		}
		for _, e := range entries {
			if len(paths) >= 64 || (len(paths) > 0 && !time.Now().Before(deadline)) {
				break
			}
			if strings.HasSuffix(e.Name(), ".pending") && e.Type().IsRegular() {
				paths = append(paths, filepath.Join(dir, e.Name()))
			}
		}
	} else {
		return err
	}
	if len(paths) == 0 {
		return s.sweepReceipts(db, dir, nil)
	}
	if _, err := db.exec("CREATE TABLE IF NOT EXISTS spool_receipts (id TEXT PRIMARY KEY)"); err != nil {
		_ = db.rollback()
		if isOperational(err) && isLockedOrBusy(err) {
			return nil
		}
		return err
	}
	if err := db.commit(); err != nil {
		_ = db.rollback()
		if isOperational(err) && isLockedOrBusy(err) {
			return nil
		}
		return err
	}
	var unlinked []string
	var outErr error
	for idx, path := range paths {
		if idx > 0 && !time.Now().Before(deadline) {
			break
		}
		id, err := s.applyEvent(db, path)
		if err == nil {
			if id != "" {
				unlinked = append(unlinked, id)
			}
			continue
		}
		if isOperational(err) {
			_ = db.rollback()
			if isLockedOrBusy(err) {
				break
			}
			outErr = err
			break
		}
		if errors.Is(err, errPyTypeValue) || isOSError(err) {
			_ = db.rollback()
			continue
		}
		outErr = err
		break
	}
	if db.inTransaction() {
		_ = db.rollback()
	}
	if serr := s.sweepReceipts(db, dir, unlinked); outErr == nil {
		outErr = serr
	}
	return outErr
}

func isOSError(err error) bool {
	var pe *fs.PathError
	var le *os.LinkError
	var pd *pyDBError
	if errors.As(err, &pd) {
		return pd.class == "OSError"
	}
	return errors.As(err, &pe) || errors.As(err, &le)
}

// applyEvent handles one pending file: ("", nil) when skipped without
// unlinking, (id, nil) when applied and unlinked.
func (s *ptStore) applyEvent(db *pyDB, path string) (string, error) {
	var raw []byte
	if s.justWritten != nil && path == s.justWrittenPath {
		raw = s.justWritten
	} else {
		var err error
		if raw, err = os.ReadFile(path); err != nil {
			return "", err
		}
	}
	data, ok := ptDecodeEvent(raw)
	if !ok {
		return "", errPyTypeValue
	}
	idv, present := data["id"]
	if !present {
		return "", errPyTypeValue
	}
	id, isStr := idv.(string)
	stem := strings.TrimSuffix(filepath.Base(path), ".pending")
	if !isStr || id != stem {
		return "", nil // `data["id"] != path.stem`: skipped, file kept
	}
	kind := "intel"
	if kv, present := data["kind"]; present {
		ks, isStr := kv.(string)
		if !isStr {
			kind = "\x00other"
		} else {
			kind = ks
		}
	}
	if kind == "hint_serves" {
		if v, present := data["reset_epoch"]; !present || v == nil {
			return "", nil
		}
	}
	if err := db.begin("BEGIN IMMEDIATE"); err != nil {
		return "", err
	}
	if !isFileFollow(path) {
		_ = db.rollback()
		return "", nil
	}
	n, err := db.exec("INSERT OR IGNORE INTO spool_receipts (id) VALUES (?)", id)
	if err != nil {
		return "", err
	}
	if n > 0 {
		if err := s.applyKind(db, kind, data); err != nil {
			return "", err
		}
	}
	if err := db.commit(); err != nil {
		return "", err
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return id, nil
		}
		return "", nil // OSError: continue without recording the id
	}
	return id, nil
}

func ptDecodeEvent(raw []byte) (map[string]any, bool) {
	m, ok := ptParsePayload(raw)
	if !ok || len(raw) == 0 {
		return nil, false
	}
	return m, true
}

func evArgs(data map[string]any, keys ...string) ([]any, error) {
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		v, present := data[k]
		if !present {
			return nil, errPyTypeValue // KeyError
		}
		a, ok := pyArg(v)
		if !ok {
			return nil, &pyDBError{class: "ProgrammingError", msg: "unsupported type"}
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *ptStore) applyKind(db *pyDB, kind string, data map[string]any) error {
	switch kind {
	case "intel":
		a, err := evArgs(data, "tool_name", "tool_use_id", "summary", "output_chars", "timestamp", "tool_use_id", "tool_use_id")
		if err != nil {
			return err
		}
		_, err = db.exec("INSERT INTO context_intel_events (tool_name, tool_use_id, summary, output_chars, timestamp) "+
			"SELECT ?, ?, ?, ?, ? WHERE ? = '' OR NOT EXISTS "+
			"(SELECT 1 FROM context_intel_events WHERE tool_use_id = ?)", a...)
		return err
	case "tool_output":
		vals, ok := data["values"].([]any)
		if _, present := data["values"]; !present {
			return errPyTypeValue
		}
		if !ok {
			return &pyDBError{class: "ProgrammingError", msg: "values"}
		}
		args := make([]any, 0, len(vals))
		for _, v := range vals {
			a, ok := pyArg(v)
			if !ok {
				return &pyDBError{class: "ProgrammingError", msg: "unsupported type"}
			}
			args = append(args, a)
		}
		if len(args) != 15 {
			return &pyDBError{class: "ProgrammingError", msg: "Incorrect number of bindings supplied"}
		}
		_, err := db.exec("INSERT OR IGNORE INTO tool_outputs (tool_use_id, tool_name, tool_type, command_or_path, "+
			"output_hash, output_chars, output_tokens_est, compressed_preview, timestamp, source_file_path, "+
			"language, archived_from, output_text, truncated, index_truncated) "+
			"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", args...)
		return err
	case "activity":
		a, err := evArgs(data, "tool_name", "bucket", "has_error", "timestamp")
		if err != nil {
			return err
		}
		if _, err := db.exec("INSERT INTO activity_log (tool_name, tool_bucket, has_error, timestamp) VALUES (?, ?, ?, ?)", a...); err != nil {
			return err
		}
		rows, err := db.query("SELECT tool_bucket, has_error FROM activity_log ORDER BY timestamp DESC, id DESC LIMIT ?", int64(10))
		if err != nil {
			return err
		}
		cnt, err := db.queryRow("SELECT COUNT(*) FROM activity_log")
		if err != nil {
			return err
		}
		if c, _ := cnt[0].(int64); c > 30 {
			if _, err := db.exec("DELETE FROM activity_log WHERE id NOT IN (SELECT id FROM activity_log ORDER BY timestamp DESC, id DESC LIMIT ?)", int64(20)); err != nil {
				return err
			}
		}
		buckets := make([]string, 0, len(rows))
		anyErr := false
		for _, r := range rows {
			b, _ := r[0].(string)
			buckets = append(buckets, b)
			if ptColTruthy(r[1]) {
				anyErr = true
			}
		}
		_, err = db.exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES ('current_mode', ?)", detectMode(buckets, anyErr))
		return err
	case "hint_serves":
		row, err := db.queryRow("SELECT value FROM session_meta WHERE key='reset_epoch'")
		if err != nil {
			return err
		}
		var current int64
		if row != nil {
			n, ok := pyColInt(row[0])
			if !ok {
				return errPyTypeValue
			}
			current = n
		}
		want, present := data["reset_epoch"]
		if !present {
			return errPyTypeValue
		}
		wn, isNum := want.(json.Number)
		if !isNum {
			return nil // int == non-number: False
		}
		if pyNumberIsInt(wn) {
			n, err := strconv.ParseInt(string(wn), 10, 64)
			if err != nil || n != current {
				return nil
			}
		} else if pyFloatOf(wn) != float64(current) {
			return nil
		}
		paths, ok := data["paths"].([]any)
		if !ok {
			return errPyTypeValue
		}
		ts, present := data["timestamp"]
		if !present {
			return errPyTypeValue
		}
		tsArg, ok := pyArg(ts)
		if !ok {
			return &pyDBError{class: "ProgrammingError", msg: "unsupported type"}
		}
		for _, p := range paths {
			pa, ok := pyArg(p)
			if !ok {
				return &pyDBError{class: "ProgrammingError", msg: "unsupported type"}
			}
			if _, err := db.exec("INSERT INTO hint_serves (file_path, served_at, credited) VALUES (?, ?, 0) "+
				"ON CONFLICT(file_path) DO NOTHING", pa, tsArg); err != nil {
				return err
			}
		}
		return nil
	case "file_edit":
		fp, ok := data["fingerprint"].(string)
		if !ok {
			return errPyTypeValue
		}
		_, err := db.exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, '1')", "checkpoint_edit:"+fp)
		return err
	case "decisions":
		row, err := db.queryRow("SELECT value FROM session_meta WHERE key='session_decisions'")
		if err != nil {
			return err
		}
		existing := []string{}
		if row != nil && ptColTruthy(row[0]) {
			text, ok := row[0].(string)
			if !ok {
				return errPyTypeValue
			}
			var list []any
			if json.Unmarshal([]byte(text), &list) != nil {
				return errPyTypeValue
			}
			for _, e := range list {
				es, ok := e.(string)
				if !ok {
					return errPyTypeValue // non-str entries: not reproduced (see spec)
				}
				existing = append(existing, es)
			}
		}
		dv, present := data["decisions"]
		if !present {
			return errPyTypeValue
		}
		list, ok := dv.([]any)
		if !ok {
			return errPyTypeValue
		}
		for _, d := range list {
			ds, ok := d.(string)
			if !ok {
				return errPyTypeValue
			}
			dup := false
			for _, e := range existing {
				if e == ds {
					dup = true
					break
				}
			}
			if !dup && len(existing) < 10 {
				existing = append(existing, ds)
			}
		}
		_, err = db.exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES ('session_decisions', ?)", pyDumps(existing, false, false))
		return err
	}
	return errPyTypeValue // ValueError("unknown spool record")
}

func ptColTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case int64:
		return x != 0
	case float64:
		return x != 0
	case string:
		return x != ""
	case []byte:
		return len(x) > 0
	}
	return true
}

// sweepReceipts is _sweep_stranded_receipts.
func (s *ptStore) sweepReceipts(db *pyDB, dir string, already []string) error {
	toDelete := append([]string(nil), already...)
	seen := map[string]bool{}
	for _, id := range toDelete {
		seen[id] = true
	}
	rows, err := db.query("SELECT id FROM spool_receipts")
	if err != nil {
		if !isOperational(err) {
			return err
		}
		rows = nil
	}
	for _, r := range rows {
		rid, ok := r[0].(string)
		if !ok {
			continue // non-str receipt ids: Python raises TypeError on the + below; never written by the hooks
		}
		if !seen[rid] {
			if _, err := os.Lstat(filepath.Join(dir, rid+".pending")); err != nil {
				toDelete = append(toDelete, rid)
				seen[rid] = true
			}
		}
	}
	if len(toDelete) == 0 {
		return nil
	}
	for _, id := range toDelete {
		if _, err := db.exec("DELETE FROM spool_receipts WHERE id = ?", id); err != nil {
			if isOperational(err) {
				_ = db.rollback()
				return nil
			}
			return err
		}
	}
	if err := db.commit(); err != nil {
		if isOperational(err) {
			_ = db.rollback()
			return nil
		}
		return err
	}
	return nil
}

// detectMode is activity_tracker.detect_mode.
func detectMode(b []string, hasErrors bool) string {
	if len(b) < 3 {
		return "general"
	}
	count := func(want ...string) int {
		n := 0
		for _, x := range b {
			for _, w := range want {
				if x == w {
					n++
					break
				}
			}
		}
		return n
	}
	edit, read := count("edit"), count("read")
	infra := count("bash_infra", "bash_git", "bash_install")
	web, other := count("web"), count("bash_other")
	switch {
	case infra >= 3:
		return "infra"
	case hasErrors && read >= 3 && edit <= 1:
		return "debug"
	case edit >= 4:
		return "code"
	case read >= 4 && edit == 0:
		return "review"
	case web >= 3:
		return "review"
	case edit >= 2 && (other >= 2 || read >= 2):
		return "code"
	}
	return "general"
}
