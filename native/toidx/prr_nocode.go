package main

// prr_nocode.go: structure_map._summarize_non_code_source for the four
// non-code kinds it knows (markdown, JSON, YAML, TOML): the heading outline,
// the JSON key tree, the YAML key tree and the TOML section list. They run
// without a parser beyond json.loads, so the native Read hook can answer them.

import (
	"encoding/json"
	"strconv"
	"strings"
)

const (
	prrMaxMDHeadings     = 20
	prrMaxMDHeadingChars = 100
	prrMaxJSONKeys       = 30
	prrMaxJSONBytes      = 100 * 1024
	prrMaxNonCodeKeys    = 30
)

// prrNonCodeCap is MAX_REPLACEMENT_CHARS_NON_CODE.
var prrNonCodeCap = map[string]int{"outline": 800, "key_tree": 800, "section_list": 600}

// prrCut is rendered[:cap-3] + "..." for a rendering over the cap.
func prrCut(rendered, kind string) string {
	cap := prrNonCodeCap[kind]
	if pyStrLen(rendered) > cap {
		return prrRuneHead(rendered, cap-3) + "..."
	}
	return rendered
}

func prrOkResult(filePath, kind, rendered string, confidence float64, lineCount int, tokensEst, sizeBytes int64) *prrSummary {
	return &prrSummary{
		replacementType: kind, text: rendered, tokens: prrEstimateFallbackTokens(rendered), confidence: confidence,
		fingerprint: prrFingerprint(filePath, kind, rendered, lineCount, sizeBytes), eligible: true, reason: "ok",
		fileTokens: tokensEst,
	}
}

// prrSummarizeNonCode is the part of _summarize_non_code_source after the
// partial-range and empty-file checks; ok=false when a JSON value is one this
// port cannot judge exactly.
func prrSummarizeNonCode(filePath, suffix, source string, tokensEst, sizeBytes int64) (*prrSummary, bool) {
	lineCount := strings.Count(source, "\n")
	if source != "" {
		lineCount++
	}
	name := prrBaseName(filePath)
	fb := func(reason string, conf float64) (*prrSummary, bool) {
		s := prrFallback(filePath, source, reason, conf, sizeBytes)
		s.fileTokens = tokensEst
		return s, true
	}
	switch suffix {
	case ".md":
		var headings []string
		for _, line := range pySplitlines(source) {
			stripped := pyStrip(line)
			if strings.HasPrefix(stripped, "#") {
				title := pyStrip(strings.TrimLeft(stripped, "#"))
				level := len(stripped) - len(strings.TrimLeft(stripped, "#"))
				if level >= 1 && level <= 4 && title != "" {
					headings = append(headings, strings.Repeat("  ", level-1)+prrRuneHead(title, prrMaxMDHeadingChars))
				}
			}
			if len(headings) >= prrMaxMDHeadings {
				break
			}
		}
		if len(headings) == 0 {
			return fb("no_headings", 0.15)
		}
		rendered := "Markdown outline for " + name + " (" + strconv.Itoa(lineCount) + " lines):\n" + strings.Join(headings, "\n")
		if len(headings) == prrMaxMDHeadings {
			rendered += "\n... (truncated at " + strconv.Itoa(prrMaxMDHeadings) + " headings)"
		}
		return prrOkResult(filePath, "outline", prrCut(rendered, "outline"), 0.90, lineCount, tokensEst, sizeBytes), true
	case ".json":
		if len(source) > prrMaxJSONBytes {
			return fb("too_large_to_parse", 0.10)
		}
		data, err := pyJSONLoads(source)
		if err == errPyJSONUnsure {
			return nil, false
		}
		if err != nil {
			return fb("parse_error", 0.10)
		}
		keys, ok := prrJSONKeys(data, 0, 2, prrMaxJSONKeys)
		if !ok {
			return nil, false
		}
		if len(keys) == 0 {
			s := prrFallback(filePath, source, "no_keys", 0.15, sizeBytes)
			s.fileTokens = tokensEst
			return s, true
		}
		rendered := "JSON structure for " + name + ":\n" + strings.Join(keys, "\n")
		return prrOkResult(filePath, "key_tree", prrCut(rendered, "key_tree"), 0.92, lineCount, tokensEst, sizeBytes), true
	case ".yaml", ".yml":
		lines := pySplitlines(source)
		indentUnit := 2
		for _, ln := range lines {
			if strings.HasPrefix(ln, " ") {
				if spaces := pyStrLen(ln) - pyStrLen(pyLstrip(ln)); spaces > 0 {
					indentUnit = spaces
					break
				}
			}
		}
		var keys []string
		for _, line := range lines {
			stripped := prrPyRstrip(line)
			if stripped == "" || strings.HasPrefix(pyLstrip(stripped), "#") {
				continue
			}
			indent := pyStrLen(line) - pyStrLen(pyLstrip(line))
			depth := indent / max(indentUnit, 1)
			if depth <= 2 && strings.Contains(stripped, ":") {
				keyPart := strings.TrimLeft(pyStrip(strings.SplitN(stripped, ":", 2)[0]), "- ")
				if keyPart != "" && !strings.HasPrefix(keyPart, "#") {
					keys = append(keys, strings.Repeat("  ", depth)+keyPart)
				}
			}
			if len(keys) >= prrMaxNonCodeKeys {
				break
			}
		}
		if len(keys) == 0 {
			return fb("no_keys", 0.15)
		}
		rendered := "YAML key tree for " + name + " (" + strconv.Itoa(lineCount) + " lines):\n" + strings.Join(keys, "\n")
		return prrOkResult(filePath, "key_tree", prrCut(rendered, "key_tree"), 0.85, lineCount, tokensEst, sizeBytes), true
	case ".toml":
		var sections, topKeys []string
		for _, line := range pySplitlines(source) {
			stripped := pyStrip(line)
			switch {
			case strings.HasPrefix(stripped, "[") && strings.HasSuffix(stripped, "]"):
				sections = append(sections, stripped)
			case strings.Contains(stripped, "=") && !strings.HasPrefix(stripped, "#"):
				key := pyStrip(strings.SplitN(stripped, "=", 2)[0])
				if key != "" && len(topKeys) < 15 {
					topKeys = append(topKeys, key)
				}
			}
		}
		if len(sections) == 0 && len(topKeys) == 0 {
			return fb("no_structure", 0.15)
		}
		parts := []string{"TOML structure for " + name + " (" + strconv.Itoa(lineCount) + " lines):"}
		if len(sections) > 0 {
			parts = append(parts, "Sections:")
			for _, s := range sections[:min(15, len(sections))] {
				parts = append(parts, "  "+s)
			}
			if len(sections) > 15 {
				parts = append(parts, "  ... ("+strconv.Itoa(len(sections)-15)+" more)")
			}
		}
		if len(topKeys) > 0 {
			parts = append(parts, "Top-level keys:")
			for _, k := range topKeys {
				parts = append(parts, "  "+k)
			}
		}
		return prrOkResult(filePath, "section_list", prrCut(strings.Join(parts, "\n"), "section_list"), 0.88, lineCount, tokensEst, sizeBytes), true
	}
	return nil, false
}

// prrJSONHint is _json_type_hint; ok=false for a value whose str() this port
// does not build.
func prrJSONHint(v any) (string, bool) {
	switch x := v.(type) {
	case pyObj:
		return "object(" + strconv.Itoa(len(x)) + " keys)", true
	case []any:
		return "array(" + strconv.Itoa(len(x)) + ")", true
	case string:
		if n := pyStrLen(x); n > 40 {
			return "string(" + strconv.Itoa(n) + "ch)", true
		}
		return `"` + x + `"`, true
	case bool:
		if x {
			return "true", true
		}
		return "false", true
	case json.Number:
		if pyNumberIsInt(x) {
			return pyIntRepr(x), true
		}
		return pyFloatStr(pyFloatOf(x)), true
	case float64:
		return pyFloatStr(x), true // NaN, Infinity
	case nil:
		return "null", true
	}
	return "", false
}

// prrJSONKeys is _extract_json_keys.
func prrJSONKeys(data any, depth, maxDepth, maxKeys int) ([]string, bool) {
	var result []string
	if depth > maxDepth || len(result) >= maxKeys {
		return result, true
	}
	switch x := data.(type) {
	case pyObj:
		n := maxKeys - len(result)
		if n < 0 {
			return nil, false // a negative slice: not reachable, not followed
		}
		for _, kv := range x[:min(n, len(x))] {
			hint, ok := prrJSONHint(kv.v)
			if !ok {
				return nil, false
			}
			result = append(result, strings.Repeat("  ", depth)+kv.k+": "+hint)
			if sub, isObj := kv.v.(pyObj); isObj && depth < maxDepth {
				inner, ok := prrJSONKeys(sub, depth+1, maxDepth, maxKeys-len(result))
				if !ok {
					return nil, false
				}
				result = append(result, inner...)
			}
			if len(result) >= maxKeys {
				break
			}
		}
	case []any:
		if len(x) > 0 {
			hint, ok := prrJSONHint(x[0])
			if !ok {
				return nil, false
			}
			result = append(result, strings.Repeat("  ", depth)+"["+strconv.Itoa(len(x))+" items, first: "+hint+"]")
		}
	}
	if len(result) > maxKeys {
		result = result[:maxKeys]
	}
	return result, true
}
