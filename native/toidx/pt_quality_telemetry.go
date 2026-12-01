package main

// pt_quality_telemetry.go: quality_checkpoint.status_telemetry(path,
// previous) (skills/token-optimizer/scripts/_measure/quality_checkpoint.py
// 86-157), the statusline usage and running-agent counters the due quality
// tick stores in the cache under "_status_telemetry" (slice B2,
// posttool-spec.md section 13). Read-only.
//
// Python keeps "_completed" in a set and stores list(set): its order is
// hash-random per process. This port keeps first-seen order (ledger).

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

const ptQTelemetryLine = 16 * 1024 * 1024

// statusTelemetry is status_telemetry(path, previous); ok=false hands off.
func (e *ptQEnv) statusTelemetry(path string, previous any) (res pyObj, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(ptQUnsure); !is {
				panic(r)
			}
			res, ok = nil, false
		}
	}()
	return e.statusTelemetryRaw(path, previous), true
}

func (e *ptQEnv) statusTelemetryRaw(path string, previous any) pyObj {
	state := pyObj{{"offset", int64(0)}, {"total_input", int64(0)}, {"cache_read", int64(0)},
		{"started", nil}, {"_pending", pyObj{}}, {"_completed", []any{}}}
	t, ok := ptQReadTranscript(path)
	if !ok {
		state = append(state, pyKV{"agents", []any{}}, pyKV{"read_from", int64(0)})
		return state
	}
	if prev, isDict := previous.(pyObj); isDict {
		if valid := t.telemetryPreviousValid(prev); valid {
			pending, ok1 := ptQMust(prev, "_pending").(pyObj)
			completed, ok2 := ptQMust(prev, "_completed").([]any)
			if !ok1 || !ok2 {
				ptQFail("previous telemetry of an unexpected shape")
			}
			state = append(pyObj(nil), prev...)
			state = pyObjSet(state, "_pending", append(pyObj(nil), pending...))
			state = pyObjSet(state, "_completed", append([]any(nil), completed...))
		}
	}
	offset := ptQInt64(ptQMust(state, "offset"))
	state = pyObjSet(state, "read_from", offset)
	if offset < 0 || offset > int64(len(t.data)) {
		ptQFail("telemetry offset outside the file")
	}

	pending := ptQMust(state, "_pending").(pyObj)
	var completed []string
	seen := map[string]bool{}
	for _, c := range ptQMust(state, "_completed").([]any) {
		s, ok := c.(string)
		if !ok {
			ptQFail("non-str completed id")
		}
		if !seen[s] {
			seen[s] = true
			completed = append(completed, s)
		}
	}
	totalInput := ptQMustNum(ptQMust(state, "total_input"))
	cacheRead := ptQMustNum(ptQMust(state, "cache_read"))
	started := ptQMust(state, "started")

	data := t.data
	pos := offset
	for pos < int64(len(data)) {
		lineStart := pos
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			pos = lineStart // a partial last line: read again next time
			break
		}
		pos += int64(nl) + 1
		line := data[lineStart:pos]
		if int64(len(line)) > ptQTelemetryLine {
			continue // overlong, and it ends with a newline
		}
		if len(line) >= 2 && (line[0] == 0 || line[1] == 0) ||
			bytes.HasPrefix(line, []byte{0xEF, 0xBB, 0xBF}) ||
			bytes.HasPrefix(line, []byte{0xFF, 0xFE}) || bytes.HasPrefix(line, []byte{0xFE, 0xFF}) {
			ptQFail("telemetry line json.loads would decode as UTF-16/32 or with a BOM")
		}
		if !utf8.Valid(line) {
			ptQFail("telemetry line that is not UTF-8")
		}
		v, err := pyJSONLoads(string(line))
		if err != nil {
			if err == errPyJSONUnsure {
				ptQFail("telemetry JSON this port cannot judge")
			}
			continue
		}
		row, isDict := v.(pyObj)
		if !isDict {
			continue
		}
		timestamp := ptQGet(row, "timestamp", nil)
		if ptQTruthy(timestamp) && started == nil {
			s, isStr := timestamp.(string)
			if !isStr {
				continue // AttributeError on .replace: the row is skipped
			}
			ep, st := e.isoEpoch(strings.ReplaceAll(s, "Z", "+00:00"), false)
			switch st {
			case ptQISOOK:
				started = pyTruncInt(ep)
			case ptQISOUnsure:
				if strings.ContainsAny(s, "0123456789") {
					ptQFail("telemetry timestamp shape")
				}
			}
		}
		message, _ := ptQGet(row, "message", nil).(pyObj)
		if message == nil {
			message = pyObj{}
		}
		rowType := ptQGet(row, "type", nil)
		if rowType == "assistant" {
			if usage, ok := ptQGet(message, "usage", nil).(pyObj); ok {
				n := func(key string) pyNum {
					val := ptQGet(usage, key, int64(0))
					num, isNum := ptQNumOf(val)
					if !isNum {
						return pyI(0)
					}
					if num.isF && !(num.f >= 0) {
						return pyI(0)
					}
					if !num.isF && num.i < 0 {
						return pyI(0)
					}
					return num
				}
				totalInput = pyAddN(totalInput, pyAddN(pyAddN(n("input_tokens"), n("cache_read_input_tokens")), n("cache_creation_input_tokens")))
				cacheRead = pyAddN(cacheRead, n("cache_read_input_tokens"))
			}
		}
		content, _ := ptQGet(message, "content", []any{}).([]any)
	blocks:
		for _, bv := range content {
			block, ok := bv.(pyObj)
			if !ok {
				continue
			}
			btype := ptQGet(block, "type", nil)
			name := ptQGet(block, "name", nil)
			if rowType == "assistant" && btype == "tool_use" && (name == "Task" || name == "Agent") {
				inp, _ := ptQGet(block, "input", nil).(pyObj)
				if inp == nil {
					inp = pyObj{}
				}
				id, isStr := ptQGet(block, "id", "").(string)
				if !isStr {
					ptQFail("non-str agent id")
				}
				desc := ptQGet(inp, "description", nil)
				if !ptQTruthy(desc) {
					desc = ptQGet(inp, "prompt", nil)
				}
				if !ptQTruthy(desc) {
					desc = ""
				}
				pending = pyObjSet(pending, id, pyObj{{"model", ptQGet(inp, "model", "")},
					{"description", pyHead(ptQPyStr(desc), 20)}, {"start_time", timestamp}, {"status", "running"}})
			}
			if btype == "tool_result" {
				switch id := ptQGet(block, "tool_use_id", nil).(type) {
				case []any, pyObj:
					break blocks // TypeError (unhashable): the rest of the row is skipped
				case string:
					if _, ok := pyObjGet(pending, id); ok && !seen[id] {
						seen[id] = true
						completed = append(completed, id)
					}
				}
			}
		}
	}

	compl := make([]any, len(completed))
	for i, c := range completed {
		compl[i] = c
	}
	var agents []any
	for _, kv := range pending {
		if !seen[kv.k] {
			agents = append(agents, kv.v)
		}
	}
	if len(agents) > 5 {
		agents = agents[len(agents)-5:]
	}
	if agents == nil {
		agents = []any{}
	}
	state = pyObjSet(state, "total_input", totalInput.value())
	state = pyObjSet(state, "cache_read", cacheRead.value())
	state = pyObjSet(state, "started", started)
	state = pyObjSet(state, "_pending", pending)
	state = pyObjSet(state, "_completed", compl)
	state = pyObjSet(state, "agents", agents)
	state = pyObjSet(state, "offset", pos)
	state = pyObjSet(state, "device", json.Number(t.dev.String()))
	state = pyObjSet(state, "inode", json.Number(t.ino.String()))
	return pyObjSet(state, "anchor", t.anchor(pos))
}

// telemetryPreviousValid is status_telemetry's check of `previous` (a
// KeyError/TypeError/ValueError means "not valid").
func (t *ptQTranscript) telemetryPreviousValid(prev pyObj) bool {
	offV, ok := pyObjGet(prev, "offset")
	if !ok {
		return false
	}
	var offset int64
	switch x := offV.(type) {
	case nil, []any, pyObj:
		return false // TypeError
	case json.Number:
		if !pyNumberIsInt(x) {
			ptQFail("int() of a float offset")
		}
		offset = ptQInt64(x)
	default:
		ptQFail("int() of an unusual offset")
	}
	if offset < 0 || offset > t.size {
		return false
	}
	devV, ok := pyObjGet(prev, "device")
	if !ok {
		return false
	}
	dev, isInt := ptQBigOf(devV)
	if !isInt || dev.Cmp(t.dev) != 0 {
		if _, isFloat := devV.(json.Number); isFloat && !isInt {
			ptQFail("float device")
		}
		return false
	}
	inoV, ok := pyObjGet(prev, "inode")
	if !ok {
		return false
	}
	ino, isInt := ptQBigOf(inoV)
	if !isInt || ino.Cmp(t.ino) != 0 {
		if _, isFloat := inoV.(json.Number); isFloat && !isInt {
			ptQFail("float inode")
		}
		return false
	}
	a, ok := pyObjGet(prev, "anchor")
	if !ok {
		return false
	}
	s, isStr := a.(string)
	return isStr && s == t.anchor(offset)
}
