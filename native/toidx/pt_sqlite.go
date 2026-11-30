package main

// pt_sqlite.go: the slice of CPython's sqlite3 module the PostToolUse port
// needs, over github.com/ncruces/go-sqlite3 (pure Go, real SQLite, the same
// file locking and WAL as the C library Python links).
//
// Python's sqlite3 runs in its legacy transaction mode in every hook module
// (isolation_level "", autocommit LEGACY): an INSERT/UPDATE/DELETE/REPLACE
// outside a transaction first issues BEGIN (deferred); commit() is COMMIT
// when a transaction is open; DDL, PRAGMA and SELECT run in autocommit;
// executescript() commits first and then runs the script as written.
// pyDB reproduces exactly that, so the locks Go takes, and when, match the
// Python writers that share the same database files.

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
)

// pyDBError is a sqlite3 exception as Python would classify it.
type pyDBError struct {
	class string // "OperationalError", "IntegrityError", "DatabaseError", ...
	msg   string // str(exc): SQLite's message without the "sqlite3: " prefix
	err   error
}

func (e *pyDBError) Error() string { return e.class + ": " + e.msg }
func (e *pyDBError) Unwrap() error { return e.err }

// lockedOrBusy is `"locked" in str(exc).lower() or "busy" in str(exc).lower()`.
func (e *pyDBError) lockedOrBusy() bool {
	m := strings.ToLower(e.msg)
	return strings.Contains(m, "locked") || strings.Contains(m, "busy")
}

func isOperational(err error) bool {
	var pe *pyDBError
	return errors.As(err, &pe) && pe.class == "OperationalError"
}

func isLockedOrBusy(err error) bool {
	var pe *pyDBError
	return errors.As(err, &pe) && pe.lockedOrBusy()
}

// pyErr maps a go-sqlite3 error onto CPython's exception classes
// (Modules/_sqlite/util.c, _pysqlite_seterror).
func pyErr(err error) error {
	if err == nil {
		return nil
	}
	var se *sqlite3.Error
	if !errors.As(err, &se) {
		return &pyDBError{class: "OperationalError", msg: err.Error(), err: err}
	}
	msg := strings.TrimPrefix(se.Error(), "sqlite3: ")
	class := "DatabaseError"
	switch se.Code() {
	case sqlite3.INTERNAL, sqlite3.NOTFOUND:
		class = "InternalError"
	case sqlite3.NOMEM:
		class = "MemoryError"
	case sqlite3.ERROR, sqlite3.PERM, sqlite3.ABORT, sqlite3.BUSY, sqlite3.LOCKED,
		sqlite3.READONLY, sqlite3.INTERRUPT, sqlite3.IOERR, sqlite3.FULL,
		sqlite3.CANTOPEN, sqlite3.PROTOCOL, sqlite3.EMPTY, sqlite3.SCHEMA:
		class = "OperationalError"
	case sqlite3.CORRUPT:
		class = "DatabaseError"
	case sqlite3.TOOBIG:
		class = "DataError"
	case sqlite3.CONSTRAINT, sqlite3.MISMATCH:
		class = "IntegrityError"
	case sqlite3.MISUSE, sqlite3.RANGE:
		class = "InterfaceError"
	}
	return &pyDBError{class: class, msg: msg, err: err}
}

// pyDB is one sqlite3.Connection.
type pyDB struct {
	c *sqlite3.Conn
}

// pyConnect is sqlite3.connect(path, timeout=timeout): no URI parsing, busy
// handler with the given timeout. withFTS registers the fts5 module (Python's
// SQLite is built with FTS5 compiled in).
func pyConnect(path string, timeout time.Duration, withFTS bool) (*pyDB, error) {
	c, err := sqlite3.OpenFlags(path, sqlite3.OPEN_READWRITE|sqlite3.OPEN_CREATE)
	if err != nil {
		return nil, pyErr(err)
	}
	if err := c.BusyTimeout(timeout); err != nil {
		c.Close()
		return nil, pyErr(err)
	}
	if withFTS {
		if err := fts5.Register(c); err != nil {
			c.Close()
			return nil, pyErr(err)
		}
	}
	return &pyDB{c: c}, nil
}

// pyConnectRO opens path read-only for a side-effect-free look (no file is
// created; ok=false when the database does not exist or cannot be read).
func pyConnectRO(path string, timeout time.Duration) (*pyDB, bool) {
	if !isFileFollow(path) {
		return nil, false
	}
	c, err := sqlite3.OpenFlags(path, sqlite3.OPEN_READONLY)
	if err != nil {
		return nil, false
	}
	if err := c.BusyTimeout(timeout); err != nil {
		c.Close()
		return nil, false
	}
	return &pyDB{c: c}, true
}

func (d *pyDB) close() {
	if d != nil && d.c != nil {
		d.c.Close()
		d.c = nil
	}
}

func (d *pyDB) inTransaction() bool { return !d.c.GetAutocommit() }

// isDML is CPython's statement check: leading whitespace and comments
// skipped, then INSERT / UPDATE / DELETE / REPLACE (case-insensitive).
func isDML(sql string) bool {
	s := sql
	for {
		s = strings.TrimLeft(s, " \t\r\n\f\v")
		switch {
		case strings.HasPrefix(s, "--"):
			i := strings.IndexByte(s, '\n')
			if i < 0 {
				return false
			}
			s = s[i+1:]
			continue
		case strings.HasPrefix(s, "/*"):
			i := strings.Index(s[2:], "*/")
			if i < 0 {
				return false
			}
			s = s[2+i+2:]
			continue
		}
		break
	}
	up := strings.ToUpper(s[:min(len(s), 7)])
	for _, kw := range []string{"INSERT", "UPDATE", "DELETE", "REPLACE"} {
		if strings.HasPrefix(up, kw) {
			return true
		}
	}
	return false
}

func bindAll(st *sqlite3.Stmt, args []any) error {
	for i, a := range args {
		var err error
		switch v := a.(type) {
		case nil:
			err = st.BindNull(i + 1)
		case string:
			err = st.BindText(i+1, v)
		case int:
			err = st.BindInt64(i+1, int64(v))
		case int64:
			err = st.BindInt64(i+1, v)
		case float64:
			err = st.BindFloat(i+1, v)
		case bool:
			if v {
				err = st.BindInt64(i+1, 1)
			} else {
				err = st.BindInt64(i+1, 0)
			}
		case []byte:
			err = st.BindBlob(i+1, v)
		default:
			return fmt.Errorf("unsupported bind type %T", a)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// exec is Connection.execute(sql, args) for a statement whose rows are not
// read. It returns the number of rows changed (cursor.rowcount for DML).
func (d *pyDB) exec(sql string, args ...any) (int64, error) {
	if isDML(sql) && !d.inTransaction() {
		if err := d.c.Exec("BEGIN "); err != nil {
			return 0, pyErr(err)
		}
	}
	st, _, err := d.c.Prepare(sql)
	if err != nil {
		return 0, pyErr(err)
	}
	defer st.Close()
	if err := bindAll(st, args); err != nil {
		return 0, &pyDBError{class: "ProgrammingError", msg: err.Error(), err: err}
	}
	for st.Step() {
	}
	if err := st.Err(); err != nil {
		return 0, pyErr(err)
	}
	if isDML(sql) {
		return d.c.Changes(), nil
	}
	return -1, nil
}

// query is execute(sql, args).fetchall(); values are nil, int64, float64,
// string or []byte.
func (d *pyDB) query(sql string, args ...any) ([][]any, error) {
	if isDML(sql) && !d.inTransaction() {
		if err := d.c.Exec("BEGIN "); err != nil {
			return nil, pyErr(err)
		}
	}
	st, _, err := d.c.Prepare(sql)
	if err != nil {
		return nil, pyErr(err)
	}
	defer st.Close()
	if err := bindAll(st, args); err != nil {
		return nil, &pyDBError{class: "ProgrammingError", msg: err.Error(), err: err}
	}
	var rows [][]any
	for st.Step() {
		n := st.ColumnCount()
		row := make([]any, n)
		for i := 0; i < n; i++ {
			switch st.ColumnType(i) {
			case sqlite3.INTEGER:
				row[i] = st.ColumnInt64(i)
			case sqlite3.FLOAT:
				row[i] = st.ColumnFloat(i)
			case sqlite3.TEXT:
				row[i] = st.ColumnText(i)
			case sqlite3.BLOB:
				row[i] = st.ColumnBlob(i, nil)
			default:
				row[i] = nil
			}
		}
		rows = append(rows, row)
	}
	if err := st.Err(); err != nil {
		return nil, pyErr(err)
	}
	return rows, nil
}

// queryRowMap is dict(execute(...).fetchone()) with sqlite3.Row: nil when
// there is no row.
func (d *pyDB) queryRowMap(sql string, args ...any) (map[string]any, error) {
	st, _, err := d.c.Prepare(sql)
	if err != nil {
		return nil, pyErr(err)
	}
	defer st.Close()
	if err := bindAll(st, args); err != nil {
		return nil, &pyDBError{class: "ProgrammingError", msg: err.Error(), err: err}
	}
	if !st.Step() {
		return nil, pyErr(st.Err())
	}
	out := map[string]any{}
	for i := 0; i < st.ColumnCount(); i++ {
		var v any
		switch st.ColumnType(i) {
		case sqlite3.INTEGER:
			v = st.ColumnInt64(i)
		case sqlite3.FLOAT:
			v = st.ColumnFloat(i)
		case sqlite3.TEXT:
			v = st.ColumnText(i)
		case sqlite3.BLOB:
			v = st.ColumnBlob(i, nil)
		}
		out[st.ColumnName(i)] = v
	}
	return out, nil
}

// queryRow is execute(...).fetchone(): nil when there is no row.
func (d *pyDB) queryRow(sql string, args ...any) ([]any, error) {
	rows, err := d.query(sql, args...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// begin runs an explicit BEGIN statement (e.g. "BEGIN IMMEDIATE"), which
// Python sends as is.
func (d *pyDB) begin(stmt string) error { return pyErr(d.c.Exec(stmt)) }

func (d *pyDB) commit() error {
	if d.inTransaction() {
		return pyErr(d.c.Exec("COMMIT"))
	}
	return nil
}

func (d *pyDB) rollback() error {
	if d.inTransaction() {
		return pyErr(d.c.Exec("ROLLBACK"))
	}
	return nil
}

// script is executescript(sql).
func (d *pyDB) script(sql string) error {
	if err := d.commit(); err != nil {
		return err
	}
	return pyErr(d.c.Exec(sql))
}

// pyInt is int(value) for a column value Python would accept, ok=false otherwise.
func pyColInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case float64:
		if x != x || x > 9.2e18 || x < -9.2e18 {
			return 0, false
		}
		return int64(x), true
	case string:
		return pyParseIntStr(x)
	}
	return 0, false
}

// pyParseIntStr is int(s) for a str: surrounding whitespace, optional sign,
// decimal digits with single underscores between them.
func pyParseIntStr(s string) (int64, bool) {
	s = pyStrip(s)
	if s == "" {
		return 0, false
	}
	neg := false
	if s[0] == '+' || s[0] == '-' {
		neg = s[0] == '-'
		s = s[1:]
	}
	if s == "" || s[0] == '_' || s[len(s)-1] == '_' {
		return 0, false
	}
	var n int64
	prevUnderscore := false
	for _, r := range s {
		if r == '_' {
			if prevUnderscore {
				return 0, false
			}
			prevUnderscore = true
			continue
		}
		prevUnderscore = false
		if r < '0' || r > '9' {
			return 0, false // non-ASCII digits: Python accepts them; treat as unsure
		}
		if n > (1<<62)/5 {
			return 0, false
		}
		n = n*10 + int64(r-'0')
	}
	if neg {
		n = -n
	}
	return n, true
}
