package main

// pt_quality.go: the quality-cache --throttle-only subcommand, delegated by
// the runner to quality_cache_gate.main (posttool-spec.md section 6). Go
// answers only "not due": the throttle marker is missing or clearly younger
// than 120 s. A due tick imports measure.py and goes to Python.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const ptQualityMarginS = 5.0

// ptQualityMarkerName is quality_cache_gate._throttle_marker's file name;
// ok=false when Path(...).stem might differ from this port's.
func ptQualityMarkerName(in map[string]any) (string, bool) {
	identity := ""
	if fp, ok := in["transcript_path"].(string); ok && fp != "" {
		if strings.HasSuffix(fp, ".") || strings.HasSuffix(fp, "/") || strings.HasSuffix(fp, `\`) {
			return "", false
		}
		for _, part := range pathParts(fp) {
			if part == "." || part == ".." {
				return "", false
			}
		}
		identity = pyStem(fp)
	} else if sid, ok := in["session_id"].(string); ok && sid != "" {
		var b strings.Builder
		for _, r := range sid {
			if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
				b.WriteRune(r)
			}
		}
		identity = b.String()
		if pyStrLen(identity) < 6 {
			identity = "unknown"
		}
	}
	if identity == "" {
		return ".quality-cache-throttle", true
	}
	var b strings.Builder
	n := 0
	for _, r := range identity {
		if n == 128 {
			break
		}
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		n++
	}
	return ".quality-cache-throttle-" + b.String(), true
}

// ptQualityIdle: the gate certainly returns without work.
func ptQualityIdle(in map[string]any, now time.Time) bool {
	if !ptLocalHost() {
		return false // Cowork resolves the cache dir through plugin data
	}
	home, ok := ptClaudeHome()
	if !ok {
		return false
	}
	name, ok := ptQualityMarkerName(in)
	if !ok {
		return false
	}
	st, err := os.Stat(filepath.Join(home, "token-optimizer", name))
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return now.Sub(st.ModTime()).Seconds() < 120-ptQualityMarginS
}
