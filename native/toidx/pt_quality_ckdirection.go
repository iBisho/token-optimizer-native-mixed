package main

// pt_quality_ckdirection.go: checkpoint_direction.py (bounded recovery of the
// recent user direction and the checkpoint constraints) plus the task-text
// helpers it reads through (quality_archive._task_user_text and
// _command_task_text), slice B4f of posttool-spec.md section 13.
//
// Whatever needs a file-system skill scan (a bare built-in slash command: the
// installed-skill lookup walks measure_components) hands off.

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	ptQDirWindowBytes = 8 * 1024 * 1024
	ptQMaxJSONLChars  = 8 * 1024 * 1024 // transcript_stream.MAX_JSONL_LINE_CHARS
)

var (
	ptQDirRuleRe = mustPy(`(?:\b(?:never|always|must|don['’]t|do not|only|cap)\b|^no\s+(?!no\b)\w+)`, reI)
	ptQDirPingRe = mustPy(`^(?:ok(?:ay)?|yes|yep|no|nope|thanks|thank you|continue|proceed|go on|remove|`+
		`status(?:\s+(?:plz|please))?|/\S+)[.!?\s]*$`, reI)
	ptQSlashCommandRe = mustPy(`<command-name>\s*/?\s*([A-Za-z0-9:_+.-]+)\s*</command-name>`, 0)

	// measure._HARNESS_TASK_PREFIXES
	ptQHarnessTaskPrefixes = []string{
		"<local-command-caveat>", "<local-command-stdout>",
		"<local-command-stderr>", "<task-notification>",
		"[SYSTEM NOTIFICATION", "[Request interrupted by user",
		"Your response above was cut off mid-stream",
	}
	// measure._LOCAL_SLASH_COMMANDS
	ptQLocalSlashCommands = map[string]bool{
		"add-dir": true, "agents": true, "bug": true, "config": true, "context": true, "continue": true,
		"cost": true, "doctor": true, "exit": true, "export": true, "fast": true, "feedback": true,
		"help": true, "hooks": true, "ide": true, "init": true, "login": true, "logout": true,
		"mcp": true, "memory": true, "model": true, "output-style": true, "permissions": true,
		"privacy-settings": true, "quit": true, "release-notes": true, "resume": true, "rewind": true,
		"settings": true, "stats": true, "status": true, "statusline": true, "terminal-setup": true,
		"theme": true, "upgrade": true, "usage": true, "vim": true,
	}
)

// ptQCommandTagLen matches _COMMAND_TASK_TAG_RE (`\s*<command-(name|message|args)>`)
// at byte offset pos: the tag name and the byte offset right after it.
func ptQCommandTag(text string, pos int) (name string, end int, ok bool) {
	i := pos
	for i < len(text) {
		r, n := utf8.DecodeRuneInString(text[i:])
		if !isPySpace(r) {
			break
		}
		i += n
	}
	const open = "<command-"
	if !strings.HasPrefix(text[i:], open) {
		return "", 0, false
	}
	i += len(open)
	for _, nm := range []string{"name", "message", "args"} {
		if strings.HasPrefix(text[i:], nm+">") {
			return nm, i + len(nm) + 1, true
		}
	}
	return "", 0, false
}

// ptQCommandTaskText is quality_archive._command_task_text.
func ptQCommandTaskText(text string) string {
	fields := map[string]string{}
	pos := 0
	for pos < len(text) {
		if pyStrip(text[pos:]) == "" {
			break
		}
		name, tagEnd, ok := ptQCommandTag(text, pos)
		if !ok {
			return ""
		}
		if _, dup := fields[name]; dup {
			return ""
		}
		closeTag := "</command-" + name + ">"
		rel := strings.Index(text[tagEnd:], closeTag)
		if rel < 0 {
			return ""
		}
		end := tagEnd + rel
		fields[name] = text[tagEnd:end]
		pos = end + len(closeTag)
	}
	m := pyFullmatch(ptQSlashCommandRe, "<command-name>"+fields["name"]+"</command-name>")
	if m == nil {
		return ""
	}
	name, _, _, _ := pyreGroup(m, 1)
	lower := strings.ToLower(name) // [A-Za-z0-9:_+.-] only
	if lower == "compact" || lower == "clear" {
		return ""
	}
	args := pyStrip(fields["args"])
	if args == "" && ptQLocalSlashCommands[lower] {
		// "and not _resolve_installed_skill(name)": the installed-skill
		// lookup is measure_components' skill scan, not ported.
		ptQFail("installed-skill lookup of a bare built-in slash command")
	}
	if args != "" {
		return "/" + name + " " + args
	}
	return "/" + name
}

// ptQTaskUserText is quality_archive._task_user_text(record).
func ptQTaskUserText(rec pyObj) string {
	if ptQTruthy(ptQGet(rec, "isMeta", nil)) || ptQTruthy(ptQGet(rec, "isCompactSummary", nil)) {
		return ""
	}
	message := ptQGet(rec, "message", pyObj{})
	content := message
	if m, ok := message.(pyObj); ok {
		content = ptQGet(m, "content", nil)
	}
	var parts []any
	switch c := content.(type) {
	case string:
		parts = []any{c}
	case []any:
		for _, b := range c {
			switch blk := b.(type) {
			case string:
				parts = append(parts, blk)
			case pyObj:
				if ptQGet(blk, "type", nil) == "text" {
					parts = append(parts, ptQGet(blk, "text", ""))
				}
			}
		}
	default:
		return ""
	}
	var texts []string
	for _, p := range parts {
		part, ok := p.(string)
		if !ok {
			continue
		}
		text := pyStrip(part)
		for strings.HasPrefix(text, "<system-reminder>") {
			end := strings.Index(text, "</system-reminder>")
			if end < 0 {
				text = ""
			} else {
				text = pyStrip(text[end+len("</system-reminder>"):])
			}
		}
		if text == "" {
			continue
		}
		harness := false
		for _, pre := range ptQHarnessTaskPrefixes {
			if strings.HasPrefix(text, pre) {
				harness = true
				break
			}
		}
		if harness {
			continue
		}
		if strings.HasPrefix(text, "<command-name>") || strings.HasPrefix(text, "<command-message>") ||
			strings.HasPrefix(text, "<command-args>") {
			text = ptQCommandTaskText(text)
			if text == "" {
				continue
			}
		}
		texts = append(texts, text)
	}
	return strings.Join(texts, "\n")
}

// ptQRedactIngest is credential_patterns.redact_credentials(text) (no custom
// patterns: the callers check customRedactionInPlay once).
func ptQRedactIngest(text string) string {
	out, ok := redactCredentials(text, false)
	if !ok {
		ptQFail("redact_credentials hand-off")
	}
	return out
}

// ptQLineRecord is json.loads(line) on a bytes line, False for a line Python
// skips (ValueError / UnicodeDecodeError).
func ptQLineRecord(line []byte) (any, bool) {
	if len(line) >= 2 && (line[0] == 0 || line[1] == 0) ||
		bytes.HasPrefix(line, []byte{0xEF, 0xBB, 0xBF}) ||
		bytes.HasPrefix(line, []byte{0xFF, 0xFE}) || bytes.HasPrefix(line, []byte{0xFE, 0xFF}) {
		ptQFail("transcript line json.loads would decode as UTF-16/32 or with a BOM")
	}
	if !utf8.Valid(line) {
		// json.loads(bytes) decodes with surrogatepass: an encoded surrogate
		// (ED A0..BF xx) parses in Python; anything else is a UnicodeDecodeError.
		for i := 0; i+1 < len(line); i++ {
			if line[i] == 0xED && line[i+1] >= 0xA0 {
				ptQFail("transcript line with an encoded surrogate")
			}
		}
		return nil, false
	}
	v, err := pyJSONLoads(string(line))
	if err != nil {
		if err == errPyJSONUnsure {
			ptQFail("transcript JSON this port cannot judge")
		}
		return nil, false
	}
	return v, true
}

// ptQReverseLines is checkpoint_direction._reverse_lines: complete JSONL
// records of the last 8 MiB, newest first; fn returns false to stop. A line
// cut by the window floor is dropped unless the window starts at the file
// start. ok=false is an OSError.
func ptQReverseLines(path string, fn func(line []byte) bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false
	}
	end := st.Size()
	floor := max(0, end-ptQDirWindowBytes)
	buf := make([]byte, end-floor)
	if n, err := f.ReadAt(buf, floor); err != nil && !(err == io.EOF && n == len(buf)) {
		return false
	}
	pieces := bytes.Split(buf, []byte{'\n'})
	for i := len(pieces) - 1; i >= 1; i-- {
		if len(pieces[i]) > 0 && !fn(pieces[i]) {
			return true
		}
	}
	if floor == 0 && len(pieces[0]) > 0 {
		fn(pieces[0])
	}
	return true
}

// ptQMergeConstraints is checkpoint_direction.merge_constraints(recent, cached).
func ptQMergeConstraints(recent, cached any) []any {
	asList := func(v any) []any {
		if !ptQTruthy(v) {
			return nil
		}
		switch x := v.(type) {
		case []any:
			return x
		case pyObj:
			// list(dict) is its keys: never a dict item.
			return make([]any, len(x))
		case string:
			return make([]any, pyStrLen(x))
		}
		ptQFail("list() of a non-list constraints value")
		return nil
	}
	items := append(append([]any{}, asList(cached)...), asList(recent)...)
	var result []any
	seen := map[string]bool{}
	for i := len(items) - 1; i >= 0; i-- {
		item, ok := items[i].(pyObj)
		if !ok {
			continue
		}
		text, ok := ptQGet(item, "text", nil).(string)
		if !ok {
			continue
		}
		key := strings.Join(strings.FieldsFunc(ptQPyLower(text), isPySpace), " ")
		if key != "" && !seen[key] {
			seen[key] = true
			result = append(result, item)
			if len(result) == 8 {
				break
			}
		}
	}
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
	return result
}

// ptQDirectionScan is checkpoint_direction.scan(...): the (up to 3) recent
// user directions and the (up to 8) constraints, both oldest first. ok=false
// is an OSError before the first line (Python still returns what it had
// collected, so a read error mid-way is not distinguishable here: the whole
// file is read at once).
func ptQDirectionScan(path string) (direction []any, constraints []any) {
	var recent, cons []any
	seen := map[string]bool{}
	ptQReverseLines(path, func(line []byte) bool {
		if len(line) > ptQMaxJSONLChars || !bytes.Contains(line, []byte(`"user"`)) {
			return true
		}
		v, ok := ptQLineRecord(line)
		if !ok {
			return true
		}
		rec, isDict := v.(pyObj)
		if !isDict || ptQGet(rec, "type", nil) != "user" || ptQTruthy(ptQGet(rec, "isSidechain", nil)) {
			return true
		}
		raw := ptQTaskUserText(rec)
		if pyStrip(raw) == "" {
			return true
		}
		text := pyStrip(ptQRedactIngest(raw))
		ident := ptQGet(rec, "uuid", nil)
		if len(recent) < 3 && pyFullmatch(ptQDirPingRe, text) == nil && ptQWordCount(text) >= 2 {
			recent = append(recent, pyObj{{"text", pyHead(text, 400)}, {"source", pyObj{{"kind", "user_message"}, {"id", ident}}}})
		}
		sents := ptQSentences(text)
		for i := len(sents) - 1; i >= 0; i-- {
			sentence := sents[i]
			cue := pySearch(ptQDirRuleRe, sentence)
			if cue == nil || strings.HasSuffix(strings.TrimRightFunc(sentence, isPySpace), "?") {
				continue
			}
			start := 0
			if cue.Index+cue.Length > 300 {
				start = max(0, cue.Index-60)
			}
			prefix := ""
			if start != 0 {
				prefix = "… "
			}
			excerpt := ptQClip(prefix+pySliceFrom(sentence, start), 300)
			key := ptQNorm(excerpt)
			if !seen[key] && len(cons) < 8 {
				seen[key] = true
				cons = append(cons, pyObj{{"text", excerpt}, {"source", pyObj{{"kind", "user_message"}, {"id", ident}}}})
			}
		}
		return !(len(recent) == 3 && len(cons) == 8)
	})
	rev := func(l []any) []any {
		out := make([]any, len(l))
		for i, v := range l {
			out[len(l)-1-i] = v
		}
		return out
	}
	return rev(recent), ptQMergeConstraints(rev(cons), nil)
}

// ptQPreviousTaskState is checkpoint_direction.previous_state(directory, sid):
// the task_state of the newest bounded sidecar of this session, or an empty
// dict.
func ptQPreviousTaskState(dir, sessionID string) pyObj {
	if sessionID == "" || sessionID == "unknown" {
		return pyObj{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return pyObj{}
	}
	type cand struct {
		path  string
		mtime int64
		isDir bool
	}
	var paths []cand
	prefix := strings.ToLower(sessionID + "-")
	for _, e := range entries {
		name := e.Name()
		// pathlib glob is case-insensitive on Windows.
		low := strings.ToLower(name)
		if !strings.HasPrefix(low, prefix) || !strings.HasSuffix(low, ".json") || len(low) < len(prefix)+len(".json") {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			return pyObj{}
		}
		paths = append(paths, cand{filepath.Join(dir, name), info.ModTime().UnixNano(), info.IsDir()})
	}
	sort.SliceStable(paths, func(i, j int) bool { return paths[i].mtime > paths[j].mtime })
	for _, c := range paths {
		info, err := os.Stat(c.path)
		if err != nil {
			return pyObj{}
		}
		if info.Size() > 512*1024 {
			continue
		}
		if c.isDir {
			return pyObj{} // read_text: IsADirectoryError
		}
		data, err := os.ReadFile(c.path)
		if err != nil || !utf8.Valid(data) {
			return pyObj{}
		}
		v, jerr := pyJSONLoads(string(data))
		if jerr != nil {
			if jerr == errPyJSONUnsure {
				ptQFail("sidecar JSON this port cannot judge")
			}
			return pyObj{}
		}
		d, isDict := v.(pyObj)
		if !isDict {
			return pyObj{} // AttributeError on .get
		}
		if sid, ok := ptQGet(d, "session_id", nil).(string); ok && sid == sessionID {
			if ts, ok := ptQGet(d, "task_state", nil).(pyObj); ok {
				return ts
			}
		}
	}
	return pyObj{}
}
