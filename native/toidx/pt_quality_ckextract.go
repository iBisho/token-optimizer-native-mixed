package main

// pt_quality_ckextract.go: continuity._extract_session_state and its helpers
// (_iter_tail_lines, _tool_result_text, _tool_call_target,
// _first_task_user_message), slice B4f of posttool-spec.md section 13.
//
// The state is built as the same generic tree Python builds (pyObj / []any,
// tuples as two- or three-element lists): compact_capture runs
// redact_credentials_deep over it before rendering and serialising, and both
// of those read the redacted tree.
//
// Anything Python would crash on (an Edit whose input is not a dict, a
// non-str path, text that is not a str) hands off: the caller then runs the
// Python checkpoint, which raises the same way it always did.

import (
	"bufio"
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

var (
	ptQQuestionRe        = mustPy(`\?|TODO|FIXME|HACK|XXX`, reI)
	ptQTodoFixmeRe       = mustPy(`\bTODO\b|\bFIXME\b`, reI)
	ptQSentenceBreakRe   = mustPy(`[.!?\n]`, 0)
	ptQExtractDecisionRe = mustPy(`\b(chose|decided|because|instead of|went with|going with|switched to|`+
		`prefer|better to|should use|will use|picking|opting for|let's use|`+
		`using .+ over|settled on|sticking with)\b`, reI)
)

// ptQUniversalLines splits b like io.StringIO(newline=None).readlines():
// "\r\n" and a lone "\r" end a line like "\n"; every line but a final partial
// one keeps its terminator (normalised to "\n").
func ptQUniversalLines(b []byte) [][]byte {
	var out [][]byte
	var cur []byte
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch c {
		case '\r':
			if i+1 < len(b) && b[i+1] == '\n' {
				i++
			}
			cur = append(cur, '\n')
			out = append(out, cur)
			cur = nil
		case '\n':
			cur = append(cur, '\n')
			out = append(out, cur)
			cur = nil
		default:
			cur = append(cur, c)
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// ptQParseLine is json.loads(line) for a str line: ok=false for a
// JSONDecodeError. Invalid UTF-8 (errors="replace" is not reproduced) and
// anything the JSON port cannot judge hand off.
func ptQParseLine(line []byte) (any, bool) {
	if !utf8.Valid(line) {
		ptQFail("transcript line that is not UTF-8 (errors=\"replace\")")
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

// ptQTailRecords is the records of _iter_tail_lines(path, n) as
// _extract_session_state consumes them: the last n valid records (deque
// maxlen=n) of the suffix window. ok=false is an OSError.
func ptQTailRecords(path string, n int) (recs []any, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, false
	}
	size := st.Size()
	if size > ptQLargeBytes {
		ptQFail("transcript over 96 MiB reads through the transcript index")
	}
	pos := size
	var buf []byte
	grow := int64(1 << 20)
	for {
		start := max(0, pos-grow)
		chunk := make([]byte, pos-start)
		if m, err := f.ReadAt(chunk, start); err != nil && !(err == io.EOF && m == len(chunk)) {
			return nil, false
		}
		buf = append(chunk, buf...)
		pos = start
		grow *= 2
		lines := ptQUniversalLines(buf)
		candidates := lines
		if pos != 0 {
			if len(lines) > 0 {
				candidates = lines[1:]
			}
		}
		valid := 0
		var parsed []any
		for _, line := range candidates {
			if utf8.RuneCount(line) > ptQMaxJSONLChars {
				if !utf8.Valid(line) {
					ptQFail("long transcript line that is not UTF-8")
				}
				continue
			}
			v, isJSON := ptQParseLine(line)
			if !isJSON {
				continue
			}
			valid++
			parsed = append(parsed, v)
		}
		if pos == 0 || valid >= n {
			// deque(maxlen=n): a non-dict value still takes a slot, the
			// extractor skips it with its isinstance check.
			if len(parsed) > n {
				parsed = parsed[len(parsed)-n:]
			}
			return parsed, true
		}
	}
}

// ptQToolResultTextOf is continuity._tool_result_text(content).
func ptQToolResultTextOf(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			switch blk := b.(type) {
			case string:
				parts = append(parts, blk)
			case pyObj:
				if t, ok := ptQGet(blk, "text", nil).(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	if !ptQTruthy(content) {
		return ""
	}
	return ptQStr(content)
}

// ptQToolCallTarget is continuity._tool_call_target(name, inp).
func ptQToolCallTarget(inp any) string {
	d, ok := inp.(pyObj)
	if !ok {
		return ""
	}
	if p := ptQOr(ptQOr(ptQGet(d, "file_path", nil), ptQGet(d, "path", nil)), ""); ptQTruthy(p) {
		return ptQStr(p)
	}
	if c := ptQOr(ptQOr(ptQGet(d, "command", nil), ptQGet(d, "cmd", nil)), ""); ptQTruthy(c) {
		return ptQStr(c)
	}
	return ""
}

// ptQFirstTaskUserMessage is continuity._first_task_user_message: the first
// user task text and its source id (id nil when missing).
func ptQFirstTaskUserMessage(path string) (text string, id any, found bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	total := 0
	for idx := 0; ; idx++ {
		if idx >= 400 || total > 8*1024*1024 {
			return "", nil, false
		}
		var line []byte
		for {
			c, err := r.ReadByte()
			if err != nil {
				break
			}
			if c == '\r' {
				if nb, err := r.Peek(1); err == nil && nb[0] == '\n' {
					_, _ = r.ReadByte()
				}
				line = append(line, '\n')
				break
			}
			line = append(line, c)
			if c == '\n' {
				break
			}
			if len(line) > 64*1024*1024 {
				ptQFail("transcript line over 64 MiB")
			}
		}
		if len(line) == 0 {
			return "", nil, false
		}
		if !utf8.Valid(line) {
			ptQFail("transcript line that is not UTF-8 (errors=\"replace\")")
		}
		n := utf8.RuneCount(line)
		total += n
		if n > ptQMaxJSONLChars {
			continue
		}
		v, isJSON := ptQParseLine(line)
		if !isJSON {
			continue
		}
		rec, isDict := v.(pyObj)
		if !isDict || ptQGet(rec, "type", nil) != "user" || ptQTruthy(ptQGet(rec, "isSidechain", nil)) {
			continue
		}
		t := pyStrip(ptQTaskUserText(rec))
		if t == "" {
			continue
		}
		var mid any
		if m, ok := ptQGet(rec, "message", nil).(pyObj); ok {
			mid = ptQGet(m, "id", nil)
		}
		return t, ptQOr(ptQGet(rec, "uuid", nil), mid), true
	}
}

func ptQSplitSentenceBreaks(s string) []string { return pySplit(ptQSentenceBreakRe, s) }

// ptQNeedStr is a value Python would pass to redact_credentials / slice as a
// str: anything else crashes there, so it hands off.
func ptQNeedStr(v any, what string) string {
	s, ok := v.(string)
	if !ok {
		ptQFail("non-str " + what)
	}
	return s
}

// ptQExtractSessionState is continuity._extract_session_state(path) with the
// default tail of 500 records. ok=false is Python's None.
func (e *ptQEnv) extractSessionState(path string) (state pyObj, ok bool) {
	const tailLines = 500
	maxFiles := e.intEnv("TOKEN_OPTIMIZER_CHECKPOINT_FILES", 10)
	redact := ptQRedactIngest

	records, readOK := ptQTailRecords(path, tailLines)
	if !readOK || len(records) == 0 {
		return nil, false
	}

	var (
		activeFiles   []any // [path, action, range]
		recentReads   []any
		decisions     []any
		openQuestions []any
		agentState    []any // [type, desc]
		errorContext  []any // [err, fix]
		todos         []any // [content, status]
		todoList      []ptQTodo
		activePlan    any
		lastUser      string
		lastAssistant string
		userTexts     []ptQTextSrc
		assistTexts   []ptQTextSrc
		toolCalls     []ptQToolCall
		toolResults   []ptQToolResultObs
		seenFiles     = map[string]bool{}
		recentErrors  []string
		fileCount     int64
	)
	hasStr := func(l []any, s string) bool {
		for _, v := range l {
			if x, isStr := v.(string); isStr && x == s {
				return true
			}
		}
		return false
	}

	for _, rv := range records {
		record, isDict := rv.(pyObj)
		if !isDict || ptQTruthy(ptQGet(record, "isSidechain", nil)) {
			continue
		}
		recType := ptQGet(record, "type", nil)

		if recType == "user" {
			text := redact(ptQTaskUserText(record))
			if pyStrip(text) != "" {
				lastUser = pyStrip(text)
				userTexts = append(userTexts, ptQTextSrc{lastUser, ptQGet(record, "uuid", nil)})
				if len(userTexts) > 80 {
					userTexts = userTexts[1:]
				}
			}
			if msg, isObj := ptQGet(record, "message", pyObj{}).(pyObj); isObj {
				if content, isList := ptQGet(msg, "content", nil).([]any); isList {
					for _, b := range content {
						blk, isBlk := b.(pyObj)
						if !isBlk || ptQGet(blk, "type", nil) != "tool_result" {
							continue
						}
						id := ptQStr(ptQOr(ptQGet(blk, "tool_use_id", nil), ""))
						toolResults = append(toolResults, ptQToolResultObs{
							toolUseID: id,
							isError:   ptQTruthy(ptQGet(blk, "is_error", nil)),
							text:      ptQResultExcerpt(redact(ptQToolResultTextOf(ptQGet(blk, "content", nil)))),
						})
						if len(toolResults) > 200 {
							toolResults = toolResults[1:]
						}
					}
				}
			}
			if pySearch(ptQQuestionRe, text) != nil {
				snippet := pyStrip(pyHead(text, 200))
				if snippet != "" && !hasStr(openQuestions, snippet) {
					openQuestions = append(openQuestions, snippet)
				}
			}
		}

		if recType == "assistant" {
			msg, isObj := ptQGet(record, "message", pyObj{}).(pyObj)
			if !isObj {
				msg = pyObj{}
			}
			assistantText := ""
			if content, isList := ptQGet(msg, "content", []any{}).([]any); isList {
				for _, b := range content {
					block, isBlk := b.(pyObj)
					if !isBlk {
						continue
					}
					switch ptQGet(block, "type", nil) {
					case "text":
						txt := redact(ptQNeedStr(ptQGet(block, "text", ""), "assistant text"))
						assistantText += txt + " "
						if pySearch(ptQExtractDecisionRe, txt) != nil {
							for _, sentence := range ptQSplitSentenceBreaks(txt) {
								if pySearch(ptQExtractDecisionRe, sentence) != nil {
									snippet := pyHead(pyStrip(sentence), 200)
									if snippet != "" && !hasStr(decisions, snippet) {
										decisions = append(decisions, snippet)
									}
									break
								}
							}
						}
						if pySearch(ptQQuestionRe, txt) != nil {
							for _, sentence := range ptQSplitSentenceBreaks(txt) {
								s := pyStrip(sentence)
								if s != "" && (strings.Contains(s, "?") || pySearch(ptQTodoFixmeRe, s) != nil) {
									if c := pyHead(s, 200); !hasStr(openQuestions, c) {
										openQuestions = append(openQuestions, c)
									}
									break
								}
							}
						}
					case "tool_use":
						toolName := ptQGet(block, "name", "")
						inp := ptQGet(block, "input", pyObj{})
						if tuid := ptQGet(block, "id", nil); ptQTruthy(tuid) {
							toolCalls = append(toolCalls, ptQToolCall{
								id:     ptQStr(tuid),
								name:   ptQStr(ptQOr(toolName, "")),
								target: pyHead(redact(ptQToolCallTarget(inp)), 200),
							})
							if len(toolCalls) > 200 {
								toolCalls = toolCalls[1:]
							}
						}
						isFileTool := toolName == "Edit" || toolName == "Write" || toolName == "Read"
						isAgentTool := toolName == "Task" || toolName == "Agent"
						if (isFileTool && fileCount < maxFiles) || isAgentTool || toolName == "TodoWrite" {
							if _, isDict := inp.(pyObj); !isDict {
								ptQFail("tool_use input that is not a dict (AttributeError in Python)")
							}
						}
						in, _ := inp.(pyObj)
						if isFileTool && fileCount < maxFiles {
							pathV := ptQGet(in, "file_path", "")
							if ptQTruthy(pathV) {
								pth := ptQNeedStr(pathV, "tool file_path (unhashable or non-str)")
								if !seenFiles[pth] {
									seenFiles[pth] = true
									action := "modified"
									if toolName == "Read" {
										action = "read"
									}
									lineRange := ""
									if off := ptQGet(in, "offset", nil); ptQTruthy(off) {
										lineRange = "line " + ptQStr(off)
										if lim := ptQGet(in, "limit", nil); ptQTruthy(lim) {
											offN, okO := ptQNumOf(off)
											limN, okL := ptQNumOf(lim)
											if !okO || !okL {
												ptQFail("offset + limit of non-numbers")
											}
											lineRange += "-" + pyAddN(offN, limN).str()
										}
									}
									if action == "modified" {
										activeFiles = append(activeFiles, []any{pth, action, lineRange})
										fileCount++
									} else {
										recentReads = append(recentReads, pth)
									}
									if strings.Contains(pth, "/docs/plans/") && strings.HasSuffix(pth, ".md") {
										activePlan = pth
									}
								}
							}
						}
						if isAgentTool {
							var agentType any
							if v, has := pyObjGet(in, "subagent_type"); has {
								agentType = v
							} else if v, has := pyObjGet(in, "description"); has {
								agentType = v
							} else {
								agentType = "unknown"
							}
							desc := pyHead(redact(ptQNeedStr(ptQGet(in, "description", ""), "agent description")), 100)
							agentState = append(agentState, []any{agentType, desc})
						}
						if toolName == "TodoWrite" {
							if tl, isList := ptQGet(in, "todos", []any{}).([]any); isList {
								todos = []any{}
								todoList = nil
								for _, t := range tl {
									td, isTD := t.(pyObj)
									if !isTD {
										continue
									}
									c := pyHead(redact(ptQNeedStr(ptQGet(td, "content", ""), "todo content")), 120)
									st := ptQGet(td, "status", "")
									todos = append(todos, []any{c, st})
									todoList = append(todoList, ptQTodo{c, st})
								}
							}
						}
					}
				}
			}

			if pyStrip(assistantText) != "" {
				lastAssistant = pyStrip(assistantText)
				assistTexts = append(assistTexts, ptQTextSrc{lastAssistant, ptQGet(record, "uuid", nil)})
				if len(assistTexts) > 60 {
					assistTexts = assistTexts[1:]
				}
			}

			lower := ptQPyLower(assistantText)
			if strings.Contains(lower, "error") || strings.Contains(lower, "failed") {
				recentErrors = append(recentErrors, pyStrip(pyHead(assistantText, 300)))
			} else if len(recentErrors) > 0 {
				if strings.Contains(lower, "fix") || strings.Contains(lower, "instead") || strings.Contains(lower, "switched") {
					errorContext = append(errorContext, []any{pyHead(recentErrors[len(recentErrors)-1], 200),
						pyStrip(pyHead(assistantText, 200))})
					recentErrors = nil
				}
			}
		}
	}

	var objective pyObj
	if objText, objID, found := ptQFirstTaskUserMessage(path); found {
		objective = pyObj{{"text", redact(objText)}, {"source", pyObj{{"kind", "user_message"}, {"id", objID}}}}
	}
	direction, constraints := ptQDirectionScan(path)

	var changed []ptQChanged
	for _, f := range activeFiles {
		fl := f.([]any)
		if fl[1] == "modified" {
			changed = append(changed, ptQChanged{fl[0].(string), "modified"})
		}
	}
	taskState := ptQBuildTaskState(userTexts, assistTexts, toolCalls, toolResults, todoList, changed, objective)
	taskState = pyObjSet(taskState, "current_direction", ptQListOrEmpty(direction))
	taskState = pyObjSet(taskState, "user_constraints", ptQListOrEmpty(constraints))

	tail := func(l []any, n int64) []any {
		out := l[pySliceTailStart(len(l), n):]
		if out == nil {
			return []any{}
		}
		return out
	}
	if todos == nil {
		todos = []any{}
	}
	return pyObj{
		{"active_files", tail(activeFiles, maxFiles)},
		{"recent_reads", tail(recentReads, maxFiles)},
		{"decisions", tail(decisions, 10)},
		{"open_questions", tail(openQuestions, 5)},
		{"agent_state", tail(agentState, 10)},
		{"error_context", tail(errorContext, 5)},
		{"todos", todos},
		{"active_plan", activePlan},
		{"current_step", pyObj{{"last_user", pyHead(lastUser, 4000)}, {"last_assistant", pyHead(lastAssistant, 500)}}},
		{"task_state", taskState},
	}, true
}

func ptQListOrEmpty(l []any) []any {
	if l == nil {
		return []any{}
	}
	return l
}
