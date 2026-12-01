package main

// pt_archive.go: archive_result.archive_result(quiet=True) for results it
// does not archive (posttool-spec.md section 4): recovery outputs, media,
// empty results and results under 4096 characters. Larger results go to
// pt_archive_big.go. Recovery commands (`measure.py expand`) are judged in
// pt_recovery.go. Still handed to Python: MCP results while
// MAX_MCP_OUTPUT_TOKENS is set (a savings row may be due).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const ptArchiveThreshold = 4096

const ptArchiveMaxSize = 5_242_880 // archive_result._ARCHIVE_MAX_SIZE

// ptIsRecoveryTool is recovery_output.is_recovery_tool for a str.
func ptIsRecoveryTool(name string) bool {
	if strings.HasPrefix(name, "mcp__") {
		parts := strings.Split(name, "__")
		if len(parts) != 3 || parts[1] == "" {
			return false
		}
		name = parts[2]
	}
	return name == "headroom_retrieve" || name == "caveman_retrieve"
}

// ptRecovery: (is recovery output, sure), recovery_output.is_recovery_output.
// A shell command is this installation's `measure.py expand` when
// ptIsExpandCommand says so; what it cannot judge hands off.
func ptRecovery(tool string, in map[string]any) (bool, bool) {
	if ptIsRecoveryTool(tool) {
		return true, true
	}
	if tool != "Bash" && tool != "PowerShell" {
		return false, true
	}
	ti, ok := in["tool_input"].(map[string]any)
	if !ok {
		return false, true
	}
	cmd, ok := ti["command"].(string)
	if !ok {
		return false, true
	}
	isExpand, sure := ptIsExpandCommand(cmd) // pt_recovery.go
	if !sure {
		ptHandOff("expand_recovery")
		return false, false
	}
	return isExpand, true
}

var ptMediaTypes = map[string]bool{"image": true, "document": true, "audio": true, "video": true}

// ptIsMedia is _is_media_block; raise=true when Python raises TypeError
// (an unhashable "type" value), which makes _contains_media_block False.
func ptIsMedia(block any) (media, raise bool) {
	d, ok := block.(map[string]any)
	if !ok {
		return false, false
	}
	if t, present := d["type"]; present {
		switch tv := t.(type) {
		case []any, map[string]any:
			return false, true
		case string:
			if ptMediaTypes[tv] {
				return true, false
			}
		}
	}
	res, ok := d["resource"].(map[string]any)
	if !ok {
		return false, false
	}
	_, blobStr := res["blob"].(string)
	return blobStr && pyTruthy(res["mimeType"]), false
}

// ptContainsMedia is _contains_media_block.
func ptContainsMedia(v any) bool {
	var cands []any
	switch x := v.(type) {
	case map[string]any:
		cands = append(cands, x)
		if c, ok := x["content"].([]any); ok {
			cands = append(cands, c...)
		}
	case []any:
		for _, it := range x {
			cands = append(cands, it)
			if d, ok := it.(map[string]any); ok {
				if c, ok := d["content"].([]any); ok {
					cands = append(cands, c...)
				}
			}
		}
	}
	for _, c := range cands {
		media, raise := ptIsMedia(c)
		if raise {
			return false
		}
		if media {
			return true
		}
	}
	return false
}

// ptResponseText is _tool_response_to_text.
func ptResponseText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool, json.Number:
		s, _ := pyStrScalar(x)
		return s
	case []any:
		var parts []string
		for _, it := range x {
			if p := ptResponseText(it); p != "" {
				parts = append(parts, p)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		var parts []string
		for _, key := range []string{"stdout", "stderr", "error", "text", "output", "result", "content"} {
			val, present := x[key]
			if !present {
				continue
			}
			text := ptResponseText(val)
			if text == "" {
				continue
			}
			if key == "stdout" || key == "stderr" || key == "error" {
				parts = append(parts, key+":\n"+text)
			} else {
				parts = append(parts, text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n\n")
		}
		return pyDumps(x, false, true)
	}
	return ""
}

// ptMCPCapMaybeSet: _resolve_mcp_cap_tokens could return a cap (env, or the
// settings.json env block naming MAX_MCP_OUTPUT_TOKENS).
func ptMCPCapMaybeSet() bool {
	if pyStrip(os.Getenv("MAX_MCP_OUTPUT_TOKENS")) != "" {
		return true
	}
	home, ok := ptClaudeHome()
	if !ok {
		return true
	}
	p := filepath.Join(home, "settings.json")
	st, err := os.Stat(p)
	if err != nil {
		return !os.IsNotExist(err)
	}
	if !st.Mode().IsRegular() || st.Size() > 1_048_576 {
		return false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return true
	}
	s := string(data)
	return strings.Contains(s, "MAX_MCP_OUTPUT_TOKENS") || strings.Contains(s, `\u`)
}

// ptArchivePlan: ok=false hands off; job=nil with ok=true means
// archive_result writes and prints nothing for this payload.
func ptArchivePlan(in map[string]any, now time.Time) (*ptArchiveJob, bool) {
	if len(in) == 0 {
		return nil, true
	}
	tool, _ := in["tool_name"].(string) // non-str tool names are refused earlier
	rec, sure := ptRecovery(tool, in)
	if !sure {
		return nil, false
	}
	if rec {
		return nil, true
	}
	raw, present := in["tool_response"]
	if !present {
		raw = ""
	}
	if ptContainsMedia(raw) {
		return nil, true
	}
	text := ptResponseText(raw)
	if text == "" {
		return nil, true
	}
	if strings.Contains(tool, "__") && ptMCPCapMaybeSet() {
		ptHandOff("mcp_cap")
		return nil, false // a savings_events row may be due
	}
	if pyStrLen(text) < ptArchiveThreshold {
		return nil, true
	}
	return ptArchiveBigPlan(in, tool, text, now)
}
