package main

// pt_refresh.go: read_cache.handle_invalidate's refresh path, for an edited
// file the session has a read-cache row for: the row is rewritten with the
// file's new size and mtime (and, in delta mode, its redacted content goes to
// cached_content) under the reset-epoch guard (posttool-spec.md section 5).

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const ptMaxContentCacheBytes = 50 * 1024

// ptFlagValue is plugin_env.interpret_flag_value for a scalar; ok=false for
// values whose str() is a repr (containers) this port does not build.
func ptFlagValue(v any) (val, decided, ok bool) {
	switch x := v.(type) {
	case bool:
		return x, true, true
	case json.Number:
		return pyFloatOf(x) != 0, true, true
	case string:
		switch strings.ToLower(pyStrip(x)) {
		case "1", "true", "yes", "on":
			return true, true, true
		case "0", "false", "no", "off", "":
			return false, true, true
		}
		return false, false, true
	case nil:
		return false, false, true // str(None) = "None": unrecognized
	}
	return false, false, false
}

// ptV5Flag is plugin_env.is_v5_flag_enabled(flag, env, default=def) for a
// local (non-cloud) run; ok=false: let Python decide.
func ptV5Flag(flag, env string, def bool) (bool, bool) {
	if v, present := os.LookupEnv(env); present {
		if val, decided, _ := ptFlagValue(v); decided {
			return val, true
		}
	}
	home, ok := ptClaudeHome()
	if !ok {
		return false, false
	}
	paths := []string{filepath.Join(home, "token-optimizer", "config.json")}
	pd, ok := ptPluginDataDir()
	if !ok {
		return false, false
	}
	if pd != "" {
		paths = append(paths, filepath.Join(pd, "config", "config.json"))
	}
	for _, p := range paths {
		if !isFileFollow(p) {
			continue
		}
		st, err := os.Stat(p)
		if err != nil {
			return false, false
		}
		if st.Size() > 1_048_576 {
			continue
		}
		cfg, ok := loadJSONObject(p, 1_048_576)
		if !ok {
			return false, false
		}
		raw, present := cfg[flag]
		if !present {
			continue
		}
		val, decided, ok := ptFlagValue(raw)
		if !ok || !decided {
			return false, false // Python warns on stderr and falls through
		}
		return val, true
	}
	return def, true
}

// ptDeltaEligible is delta_diff.is_delta_eligible.
func ptDeltaEligible(p string) bool {
	name := strings.ToLower(filepath.Base(p))
	switch name {
	case "makefile", "dockerfile", "gemfile", "rakefile", "procfile", "jenkinsfile", ".gitignore", ".dockerignore":
		return true
	}
	if strings.HasPrefix(name, ".env") {
		return false
	}
	ext := ""
	if i := strings.LastIndex(name, "."); i > 0 && i < len(name)-1 {
		ext = name[i:]
	}
	switch ext {
	case ".py", ".js", ".ts", ".jsx", ".tsx", ".rb", ".rs", ".go", ".java", ".kt", ".swift", ".c", ".cpp", ".h", ".hpp",
		".cs", ".php", ".sh", ".bash", ".zsh", ".fish", ".yaml", ".yml", ".toml", ".json", ".xml", ".html", ".css",
		".scss", ".less", ".sql", ".md", ".txt", ".cfg", ".ini", ".vue", ".svelte", ".astro", ".ex", ".exs", ".erl", ".hs",
		".lua", ".r", ".jl", ".dart", ".scala", ".clj", ".tf", ".hcl", ".dockerfile", ".makefile":
		return true
	}
	return false
}

// ptTextRead is open(p, encoding="utf-8", errors="replace").read() for a
// valid UTF-8 file (universal newlines); ok=false for invalid UTF-8 (the
// replace handler's per-byte U+FFFD is not reproduced).
func ptTextRead(p string) (string, os.FileInfo, bool) {
	f, err := os.Open(p)
	if err != nil {
		return "", nil, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", nil, false
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(f); err != nil {
		return "", nil, false
	}
	b := buf.Bytes()
	if !utf8.Valid(b) {
		return "", nil, false
	}
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	b = bytes.ReplaceAll(b, []byte("\r"), []byte("\n"))
	return string(b), st, true
}

func ptTokensFromBytes(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return max(1, int64(math.Ceil(float64(n)/3.3)))
}

// ptRefreshJob is the refresh of one existing file_reads row.
type ptRefreshJob struct {
	delta bool
}

// ptRefreshPlan: the parts of the refresh that must be certain up front.
func ptRefreshPlan(filePath string) (*ptRefreshJob, bool) {
	delta, ok := ptV5Flag("v5_delta_mode", "TOKEN_OPTIMIZER_READ_CACHE_DELTA", true)
	if !ok {
		return nil, false
	}
	if delta && ptDeltaEligible(filePath) {
		fc, _, ok := ptTextRead(filePath)
		if !ok {
			return nil, false
		}
		if len(fc) <= ptMaxContentCacheBytes {
			if _, ok := redactCredentials(fc, false); !ok {
				return nil, false
			}
		}
	}
	return &ptRefreshJob{delta: delta}, true
}

// run is the refresh after get_file_entry returned a row; epoch is what
// snapshot_reset_epoch returned (nil = "unavailable").
func (j *ptRefreshJob) run(s *ptStore, db *pyDB, filePath string, row map[string]any, epoch *int64) {
	purge := func() {
		_, _ = db.exec("DELETE FROM file_reads WHERE file_path = ?", filePath)
		_ = db.commit()
		_, _ = db.exec("DELETE FROM cached_content WHERE file_path = ?", filePath)
		_ = db.commit()
	}
	st, err := os.Stat(filePath)
	if err != nil {
		purge()
		return
	}
	contentHash := row["content_hash"]
	var newFC, newHash string
	haveNew := false
	if j.delta {
		cached, err := db.queryRow("SELECT * FROM cached_content WHERE file_path = ?", filePath)
		if err != nil {
			purge()
			return
		}
		if cached != nil {
			if ptDeltaEligible(filePath) {
				fc, fst, ok := ptTextRead(filePath)
				if !ok {
					if _, err := os.Stat(filePath); err != nil {
						purge()
						return
					}
				} else {
					st = fst
					if len(fc) <= ptMaxContentCacheBytes {
						if safe, ok := redactCredentials(fc, false); ok {
							newFC, newHash, haveNew = safe, ptSHA256Hex(safe), true
						}
					} else {
						contentHash = nil
						_, _ = db.exec("DELETE FROM cached_content WHERE file_path = ?", filePath)
						_ = db.commit()
					}
				}
			} else {
				contentHash = nil
				_, _ = db.exec("DELETE FROM cached_content WHERE file_path = ?", filePath)
				_ = db.commit()
			}
		}
	}
	now := ptNow()
	if haveNew {
		contentHash = newHash
		if !s.overSizeCap() {
			if _, err := db.exec(`INSERT INTO cached_content (file_path, content, content_hash, cached_at)
               VALUES (?, ?, ?, ?)
               ON CONFLICT(file_path) DO UPDATE SET
                 content=excluded.content,
                 content_hash=excluded.content_hash,
                 cached_at=excluded.cached_at
            `, filePath, newFC, newHash, ptNow()); err != nil {
				purge()
				return
			}
			if err := db.commit(); err != nil {
				purge()
				return
			}
		}
		verify, err := db.queryRow("SELECT content_hash FROM cached_content WHERE file_path = ?", filePath)
		if err != nil {
			purge()
			return
		}
		if verify == nil || verify[0] != any(newHash) {
			contentHash = nil
			_, _ = db.exec("DELETE FROM cached_content WHERE file_path = ?", filePath)
			_ = db.commit()
		}
	}
	readCount, ok := pyColInt(row["read_count"])
	if !ok {
		purge()
		return
	}
	// upsert_file_entry(..., expected_reset_epoch=epoch)
	if err := db.begin("BEGIN IMMEDIATE"); err != nil {
		_ = db.rollback()
		purge()
		return
	}
	cur, err := db.queryRow("SELECT value FROM session_meta WHERE key = 'reset_epoch'")
	if err != nil {
		_ = db.rollback()
		purge()
		return
	}
	var current int64
	if cur != nil && cur[0] != nil {
		n, ok := pyColInt(cur[0])
		if !ok {
			_ = db.rollback()
			return
		}
		current = n
	}
	if epoch == nil || current != *epoch {
		_ = db.rollback()
		return
	}
	if _, err := db.exec(`INSERT INTO file_reads
               (file_path, mtime_ns, size_bytes, ranges_seen, tokens_est,
                read_count, content_hash, last_access,
                last_replacement_fingerprint, last_replacement_type,
                repeat_replacement_count, last_structure_reason,
                last_structure_confidence, last_tool_use_id, delta_debit_tokens)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(file_path) DO UPDATE SET
                 mtime_ns=excluded.mtime_ns,
                 size_bytes=excluded.size_bytes,
                 ranges_seen=excluded.ranges_seen,
                 tokens_est=excluded.tokens_est,
                 read_count=excluded.read_count,
                 content_hash=excluded.content_hash,
                 last_access=excluded.last_access,
                 last_replacement_fingerprint=excluded.last_replacement_fingerprint,
                 last_replacement_type=excluded.last_replacement_type,
                 repeat_replacement_count=excluded.repeat_replacement_count,
                 last_structure_reason=excluded.last_structure_reason,
                 last_structure_confidence=excluded.last_structure_confidence,
                 last_tool_use_id=excluded.last_tool_use_id,
                 delta_debit_tokens=excluded.delta_debit_tokens
            `, filePath, st.ModTime().UnixNano(), st.Size(), "[]", ptTokensFromBytes(st.Size()), readCount,
		contentHash, now, "", "", int64(0), "", 0.0, row["last_tool_use_id"], int64(0)); err != nil {
		_ = db.rollback()
		purge()
		return
	}
	if err := db.commit(); err != nil {
		_ = db.rollback()
		purge()
	}
}
