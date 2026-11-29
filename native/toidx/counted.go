package main

// "counted" compute kind: counted_subagents.walk and
// counted_subagents.index_results, the two transcript passes of the counted
// savings engine, over one raw transcript (they read every line, so there is
// no projection). Job line:
//
//	counted\t<path>\t<"1" for a sub-agent transcript (sidechain=True), else "">
//
// Result:
//
//	{"turns":    [[ts, model, prompt tokens|null, [write, 1h, 5m, read]|null], ...],
//	 "compacts": [ts, ...],
//	 "markers":  [[ts|null, tokens|null], ...] | null,
//	 "results":  [[ts, tool_use_id|null, tool name, command|null, pointer chars|null], ...]}
//
// ts is the naive "YYYY-MM-DDTHH:MM:SS" datetime strptime produced; model and
// tool name are the raw JSON values. "markers" is null when collecting them
// would raise in Python (a size made only of commas, or too long): Python then
// walks the file itself. Anything else Go does not reproduce exactly falls
// back for the whole file (fb).

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/valyala/fastjson"
)

var (
	// measure._COUNTED_MARKER_RX and counted_subagents._POINTER_SIZE_RX. Both
	// are ASCII-only in Go; the second uses \d in Python (any Unicode digit),
	// see pointerWindowSafe.
	countedMarkerRx  = regexp.MustCompile(`Full result archived(?: \(([0-9,]+) chars\))?`)
	countedPointerRx = regexp.MustCompile(`\[Full result archived \(([0-9]{1,3}(?:,[0-9]{3})*|[0-9]+) chars`)

	tagArchived   = []byte("Full result archived")
	tagAssistantQ = []byte(`"assistant"`)
	tagCompact    = []byte("compact_boundary")
	tagToolUse    = []byte(`"tool_use"`)
	tagToolResult = []byte(`"tool_result"`)
)

// rawTranscriptLines is transcript_stream._raw_lines: lines split on "\n"
// only, a line longer than LINE_BYTES (newline included) skipped. The slice
// is only valid during the callback.
func rawTranscriptLines(r io.Reader, yield func([]byte)) error {
	br := bufio.NewReaderSize(r, 1<<20)
	var acc []byte
	total := 0
	for {
		chunk, err := br.ReadSlice('\n')
		total += len(chunk)
		if total <= lineBytes {
			acc = append(acc, chunk...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && err != io.EOF {
			return err
		}
		if total > 0 && total <= lineBytes {
			yield(acc)
		}
		acc, total = acc[:0], 0
		if err == io.EOF {
			return nil
		}
	}
}

// countedParse is `json.loads(line)` with `except ValueError: continue`.
// ok=false: Python surely fails to decode the line too.
func countedParse(p *fastjson.Parser, line []byte) (val, bool) {
	if !utf8.Valid(line) {
		fb("invalid utf-8") // Python decodes with errors="replace" first
	}
	if !json.Valid(line) {
		// json.loads accepts NaN/Infinity/-Infinity where JSON does not, and
		// raises RecursionError (not ValueError) on deep nesting.
		if bytes.Contains(line, []byte("NaN")) || bytes.Contains(line, []byte("Infinity")) ||
			bytes.Count(line, []byte("["))+bytes.Count(line, []byte("{")) > 900 {
			fb("non-standard JSON")
		}
		return nil, false
	}
	if hasSurrogateEscape(line) {
		fb("surrogate escape")
	}
	if longDigitRun(line) {
		fb("long integer") // Python refuses ints over 4300 digits (ValueError)
	}
	v, err := p.ParseBytes(line)
	if err != nil {
		fb("parse") // e.g. nesting fastjson refuses; Python decides
	}
	return v, true
}

// hasSurrogateEscape: a \uD800-\uDFFF escape (Go and Python decode lone
// surrogates differently).
func hasSurrogateEscape(b []byte) bool {
	i := bytes.Index(b, []byte(`\u`))
	if i < 0 {
		return false
	}
	for ; i+5 < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		if b[i+1] == '\\' {
			i++
			continue
		}
		if b[i+1] == 'u' && (b[i+2] == 'd' || b[i+2] == 'D') {
			switch b[i+3] {
			case '8', '9', 'a', 'b', 'c', 'd', 'e', 'f', 'A', 'B', 'C', 'D', 'E', 'F':
				return true
			}
		}
	}
	return false
}

// longDigitRun: 4300 or more consecutive ASCII digits anywhere in the line.
func longDigitRun(b []byte) bool {
	run := 0
	for _, c := range b {
		if c >= '0' && c <= '9' {
			run++
			if run >= 4300 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

// countedTS is datetime.strptime(str(ts)[:19], "%Y-%m-%dT%H:%M:%S") for a
// JSON string. ok=false means Python surely raises (empty, or not starting
// with a digit). Only the canonical shape is parsed here; any other string
// Python might still accept (strptime takes one-digit fields, Unicode
// digits, a lowercase "t") falls back.
func countedTS(v val) (sec int64, iso string, ok bool) {
	s := strVal(v)
	if s == "" {
		return 0, "", false
	}
	if c := s[0]; c < utf8.RuneSelf && (c < '0' || c > '9') {
		return 0, "", false // %Y must start with a digit
	}
	if len(s) < 19 {
		fb("timestamp shape")
	}
	head := s[:19]
	for i := 0; i < 19; i++ {
		if head[i] >= utf8.RuneSelf {
			fb("timestamp shape")
		}
	}
	if head[4] != '-' || head[7] != '-' || head[10] != 'T' || head[13] != ':' || head[16] != ':' {
		fb("timestamp shape")
	}
	var f [6]int
	for k, at := range [6][2]int{{0, 4}, {5, 2}, {8, 2}, {11, 2}, {14, 2}, {17, 2}} {
		n, good := digits(head, at[0], at[1])
		if !good {
			fb("timestamp shape")
		}
		f[k] = n
	}
	y, mo, d, h, mi, se := f[0], f[1], f[2], f[3], f[4], f[5]
	if y < 1 || mo < 1 || mo > 12 || d < 1 || h > 23 || mi > 59 || se > 59 {
		fb("timestamp range")
	}
	wall := time.Date(y, time.Month(mo), d, h, mi, se, 0, time.UTC)
	if wall.Day() != d || wall.Month() != time.Month(mo) {
		fb("timestamp range") // e.g. Feb 30
	}
	return wall.Unix(), head, true
}

// ---- walk ---------------------------------------------------------------------

// ppVal is one value of walk's prompt_parts: present, an int, its value.
type ppVal struct {
	set, isInt bool
	n          int64
}

const (
	ppInput = iota
	ppRead
	ppCreate
	pp1h
	pp5m
)

type promptParts [5]ppVal

func (pp *promptParts) get0(k int) int64 {
	if pp[k].set {
		return pp[k].n
	}
	return 0
}

// pyIntVal classifies a usage value as walk's isinstance(v, int) sees it.
func pyIntVal(v val) ppVal {
	switch jkind(v) {
	case 't', 'f':
		fb("bool usage value") // bool is an int in Python; not reproduced
	case '0':
		var buf [32]byte
		lit := v.MarshalTo(buf[:0])
		if bytes.ContainsAny(lit, ".eE") {
			return ppVal{set: true} // a float
		}
		n, err := strconv.ParseInt(string(lit), 10, 64)
		if err != nil || n > maxExactInt || n < -maxExactInt {
			fb("integer beyond 2^53")
		}
		return ppVal{set: true, isInt: true, n: n}
	}
	return ppVal{set: true}
}

type countedTurn struct {
	sec       int64
	iso       string
	model     []byte // JSON
	modelTrue bool   // bool(model)
	prompt    int64
	hasPrompt bool
	cc        [4]int64
}

type countedSeen struct {
	index int
	parts promptParts
}

type countedWalk struct {
	sidechain bool
	turns     []countedTurn
	compacts  []countedTurn // sec + iso only
	markers   [][]byte
	markersOK bool
	seen      map[string]countedSeen
	lastISO   string
	lastSet   bool
}

// marker is the collect_markers branch, run on every line before the filter.
func (w *countedWalk) marker(line []byte) {
	if !bytes.Contains(line, tagArchived) {
		return
	}
	ts := jsonNull
	if w.lastSet {
		ts = jsonStr(w.lastISO)
	}
	tok := jsonNull
	if m := countedMarkerRx.FindSubmatchIndex(line); m != nil && m[2] >= 0 {
		ds := strings.ReplaceAll(string(line[m[2]:m[3]]), ",", "")
		if ds == "" || len(ds) > 18 {
			w.markersOK = false // int("") raises; very long sizes are not ported
			return
		}
		n, _ := strconv.ParseInt(ds, 10, 64)
		tok = jsonInt(max(1, n/4))
	}
	w.markers = append(w.markers, encodeArr([][]byte{ts, tok}))
}

func (w *countedWalk) record(rec val) {
	t := get(rec, "type")
	var sec int64
	var iso string
	hasDT := false
	if ts := get(rec, "timestamp"); truthy(ts) && isStr(ts) {
		sec, iso, hasDT = countedTS(ts) // a non-str timestamp never parses
	}
	if hasDT {
		w.lastISO, w.lastSet = iso, true
	}
	if strEq(t, "system") && strEq(get(rec, "subtype"), "compact_boundary") {
		if hasDT {
			w.compacts = append(w.compacts, countedTurn{sec: sec, iso: iso})
		}
		return
	}
	if !strEq(t, "assistant") || (truthy(get(rec, "isSidechain")) && !w.sidechain) {
		return
	}
	msg := get(rec, "message") // `or {}`: a falsy message has no usage
	if !isObj(msg) || !truthy(get(msg, "usage")) {
		return
	}
	if !hasDT {
		return // (Python computes the request key first; it has no effect)
	}
	rid := usageRequestKey(rec, msg)
	rawModel := get(msg, "model")
	var usage val
	if u := get(msg, "usage"); isObj(u) {
		usage = u
	}
	var parts promptParts
	for k, name := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		if v := get(usage, name); v != nil {
			parts[k] = pyIntVal(v)
		}
	}
	var nested val
	if n := get(usage, "cache_creation"); isObj(n) {
		nested = n
	}
	for _, e := range [2]struct {
		k    int
		name string
	}{{pp1h, "ephemeral_1h_input_tokens"}, {pp5m, "ephemeral_5m_input_tokens"}} {
		k, name := e.k, e.name
		nv, uv := get(nested, name), get(usage, name)
		if nv == nil && uv == nil {
			continue
		}
		// nested.get(key) or usage.get(key, 0)
		if v := orVal(nv, uv); v != nil {
			parts[k] = pyIntVal(v)
		} else {
			parts[k] = ppVal{set: true, isInt: true}
		}
	}
	prev, seen := w.seen[rid]
	if rid != "" && seen {
		for k, value := range prev.parts {
			cur := parts[k]
			if value.set && value.isInt && (!cur.set || !cur.isInt || value.n > cur.n) {
				parts[k] = value
			}
		}
	}
	nt := countedTurn{sec: sec, iso: iso}
	ok := parts[ppInput].set
	for _, v := range parts {
		if v.set && (!v.isInt || v.n < 0) {
			ok = false
		}
	}
	if ok {
		creation := max(parts.get0(ppCreate), parts.get0(pp1h)+parts.get0(pp5m))
		if creation > maxExactInt {
			fb("integer beyond 2^53") // _context_token_count goes through float()
		}
		nt.hasPrompt = true
		nt.prompt = parts.get0(ppInput) + parts.get0(ppRead) + creation
		nt.cc = [4]int64{creation, parts.get0(pp1h), parts.get0(pp5m), parts.get0(ppRead)}
	}
	if rid != "" && seen {
		p := &w.turns[prev.index]
		if !p.modelTrue { // previous[1] or raw_model
			p.model, p.modelTrue = rawOrNullV(rawModel), truthy(rawModel)
		}
		p.hasPrompt, p.prompt, p.cc = nt.hasPrompt, nt.prompt, nt.cc
		w.seen[rid] = countedSeen{prev.index, parts}
		return
	}
	if rid != "" {
		w.seen[rid] = countedSeen{len(w.turns), parts}
	}
	nt.model = jsonNull
	if isStr(rawModel) {
		if s := strVal(rawModel); !strings.HasPrefix(s, "<") {
			nt.model, nt.modelTrue = jsonStr(s), s != ""
		}
	}
	w.turns = append(w.turns, nt)
}

func (w *countedWalk) encode() (turns, compacts, markers []byte) {
	sort.SliceStable(w.turns, func(a, b int) bool { return w.turns[a].sec < w.turns[b].sec })
	sort.SliceStable(w.compacts, func(a, b int) bool { return w.compacts[a].sec < w.compacts[b].sec })
	items := make([][]byte, len(w.turns))
	for i, t := range w.turns {
		prompt, cc := jsonNull, jsonNull
		if t.hasPrompt {
			prompt = jsonInt(t.prompt)
			cc = encodeArr([][]byte{jsonInt(t.cc[0]), jsonInt(t.cc[1]), jsonInt(t.cc[2]), jsonInt(t.cc[3])})
		}
		items[i] = encodeArr([][]byte{jsonStr(t.iso), t.model, prompt, cc})
	}
	cs := make([][]byte, len(w.compacts))
	for i, c := range w.compacts {
		cs[i] = jsonStr(c.iso)
	}
	markers = jsonNull
	if w.markersOK {
		markers = encodeArr(w.markers)
	}
	return encodeArr(items), encodeArr(cs), markers
}

// ---- index_results ------------------------------------------------------------

type countedUse struct {
	name    []byte // JSON
	command []byte // JSON string or null
}

type countedIndex struct {
	sidechain bool
	uses      map[string]countedUse
	results   [][]byte
}

// assignedRune: the rune has a General_Category in Go's Unicode tables.
func assignedRune(r rune) bool {
	return unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z,
		unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs)
}

// pointerWindowSafe: Python's \d also matches non-ASCII decimal digits, and
// Python may know characters Go's tables do not; either falls back.
func pointerWindowSafe(s string) bool {
	for _, r := range s {
		if r >= utf8.RuneSelf && (unicode.IsDigit(r) || !assignedRune(r)) {
			return false
		}
	}
	return true
}

// lastRunes is s[-n:] in code points.
func lastRunes(s string, n int) string {
	i := len(s)
	for k := 0; k < n && i > 0; k++ {
		_, size := utf8.DecodeLastRuneInString(s[:i])
		i -= size
	}
	return s[i:]
}

// texts is counted_subagents._texts.
func countedTexts(content val) []string {
	if isStr(content) {
		return []string{strVal(content)}
	}
	var out []string
	for _, b := range items(content) {
		if isObj(b) && strEq(get(b, "type"), "text") && isStr(get(b, "text")) {
			out = append(out, strVal(get(b, "text")))
		}
	}
	return out
}

func (x *countedIndex) record(rec val) {
	if truthy(get(rec, "isSidechain")) && !x.sidechain {
		return
	}
	var content val
	if msg := get(rec, "message"); isObj(msg) {
		content = get(msg, "content")
	}
	if !isArr(content) {
		return
	}
	tsDone, tsOK := false, false
	var iso string
	for _, block := range items(content) {
		if !isObj(block) {
			continue
		}
		btype := get(block, "type")
		if strEq(btype, "tool_use") && truthy(get(block, "id")) {
			id := get(block, "id")
			if !isStr(id) {
				fb("non-string tool id") // dict key semantics of other types are not ported
			}
			command := jsonNull
			if in := get(block, "input"); isObj(in) && truthy(in) {
				if c := get(in, "command"); isStr(c) {
					command = jsonStr(strVal(c))
				}
			}
			x.uses[strVal(id)] = countedUse{rawOrNullV(get(block, "name")), command}
			continue
		}
		if !strEq(btype, "tool_result") {
			continue
		}
		if !tsDone { // strptime(str(record.get("timestamp"))[:19], ...)
			tsDone = true
			if ts := get(rec, "timestamp"); isStr(ts) {
				_, iso, tsOK = countedTS(ts)
			} // None and every other type: str() never parses
		}
		if !tsOK {
			continue
		}
		tid := get(block, "tool_use_id")
		tidOut := jsonNull
		name, command := jsonNull, jsonNull
		if !isNone(tid) {
			if !isStr(tid) {
				fb("non-string tool_use_id")
			}
			tidOut = jsonStr(strVal(tid))
			if u, ok := x.uses[strVal(tid)]; ok {
				name, command = u.name, u.command
			}
		}
		size := jsonNull
		if text := strings.Join(countedTexts(get(block, "content")), "\n"); strings.Contains(text, "Full result archived") {
			window := lastRunes(text, 2000)
			if !pointerWindowSafe(window) {
				fb("non-ASCII digit near an archive pointer")
			}
			if m := countedPointerRx.FindStringSubmatch(window); m != nil {
				ds := strings.ReplaceAll(m[1], ",", "")
				if len(ds) > 18 {
					fb("pointer size")
				}
				n, _ := strconv.ParseInt(ds, 10, 64)
				size = jsonInt(n)
			}
		}
		x.results = append(x.results, encodeArr([][]byte{jsonStr(iso), tidOut, name, command, size}))
	}
}

// ---- driver -------------------------------------------------------------------

func computeCounted(r io.Reader, sidechain bool, p *fastjson.Parser) []byte {
	w := &countedWalk{sidechain: sidechain, markersOK: true, seen: map[string]countedSeen{}}
	x := &countedIndex{sidechain: sidechain, uses: map[string]countedUse{}}
	err := rawTranscriptLines(r, func(line []byte) {
		w.marker(line)
		walkLine := bytes.Contains(line, tagAssistantQ) || bytes.Contains(line, tagCompact)
		indexLine := bytes.Contains(line, tagToolUse) || bytes.Contains(line, tagToolResult)
		if !walkLine && !indexLine {
			return
		}
		rec, ok := countedParse(p, line)
		if !ok || !isObj(rec) {
			return
		}
		if walkLine {
			w.record(rec)
		}
		if indexLine {
			x.record(rec)
		}
	})
	if err != nil {
		fb("read")
	}
	turns, compacts, markers := w.encode()
	return obj{{"turns", turns}, {"compacts", compacts}, {"markers", markers},
		{"results", encodeArr(x.results)}}.encode()
}
