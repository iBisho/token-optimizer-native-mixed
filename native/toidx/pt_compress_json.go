package main

// pt_compress_json.go: bash_compress slice 5e, the json and docker_output
// handlers of bash_compress.compress(), with an order-preserving port of
// json.loads (duplicate keys keep their first position and take the last
// value; NaN/Infinity literals; arbitrary-size ints) and json.dumps with
// indent=2.

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf16"
)

var (
	errPyJSONDecode = errors.New("json.JSONDecodeError") // caught by the handlers
	errPyJSONUnsure = errors.New("json: not sure")       // hand off
)

const ptJSONMaxDepth = 200 // RecursionError's exact depth is not knowable here

type pyJSONParser struct {
	s     []rune
	i     int
	depth int
}

// pyJSONLoads is json.loads(s): values are nil, bool, string, json.Number,
// float64 (NaN/Infinity), []any and pyObj.
func pyJSONLoads(s string) (any, error) {
	p := &pyJSONParser{s: []rune(s)}
	p.ws()
	v, err := p.value()
	if err != nil {
		return nil, err
	}
	p.ws()
	if p.i != len(p.s) {
		return nil, errPyJSONDecode // Extra data
	}
	return v, nil
}

func (p *pyJSONParser) ws() {
	for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t' || p.s[p.i] == '\n' || p.s[p.i] == '\r') {
		p.i++
	}
}

func (p *pyJSONParser) lit(word string) bool {
	w := []rune(word)
	if p.i+len(w) > len(p.s) {
		return false
	}
	for k, r := range w {
		if p.s[p.i+k] != r {
			return false
		}
	}
	p.i += len(w)
	return true
}

func isASCIIDigit(r rune) bool { return r >= '0' && r <= '9' }

func (p *pyJSONParser) value() (any, error) {
	if p.i >= len(p.s) {
		return nil, errPyJSONDecode
	}
	switch c := p.s[p.i]; {
	case c == '"':
		p.i++
		return p.str()
	case c == '{':
		p.i++
		return p.object()
	case c == '[':
		p.i++
		return p.array()
	case c == 'n' && p.lit("null"):
		return nil, nil
	case c == 't' && p.lit("true"):
		return true, nil
	case c == 'f' && p.lit("false"):
		return false, nil
	case c == 'N' && p.lit("NaN"):
		return math.NaN(), nil
	case c == 'I' && p.lit("Infinity"):
		return math.Inf(1), nil
	case c == '-' || isASCIIDigit(c):
		return p.number()
	}
	return nil, errPyJSONDecode
}

func (p *pyJSONParser) number() (any, error) {
	start := p.i
	if p.s[p.i] == '-' {
		if p.i+1 >= len(p.s) || !isASCIIDigit(p.s[p.i+1]) {
			if p.lit("-Infinity") {
				return math.Inf(-1), nil
			}
			return nil, errPyJSONDecode
		}
		p.i++
	}
	if p.s[p.i] == '0' {
		p.i++
	} else {
		for p.i < len(p.s) && isASCIIDigit(p.s[p.i]) {
			p.i++
		}
	}
	isFloat := false
	if p.i+1 < len(p.s) && p.s[p.i] == '.' && isASCIIDigit(p.s[p.i+1]) {
		isFloat = true
		p.i += 2
		for p.i < len(p.s) && isASCIIDigit(p.s[p.i]) {
			p.i++
		}
	}
	if p.i < len(p.s) && (p.s[p.i] == 'e' || p.s[p.i] == 'E') {
		j := p.i + 1
		if j < len(p.s) && (p.s[j] == '+' || p.s[j] == '-') {
			j++
		}
		if j < len(p.s) && isASCIIDigit(p.s[j]) {
			for j < len(p.s) && isASCIIDigit(p.s[j]) {
				j++
			}
			isFloat = true
			p.i = j
		}
	}
	text := string(p.s[start:p.i])
	if !isFloat && len(strings.TrimPrefix(text, "-")) > 4300 {
		return nil, errPyJSONUnsure // int() raises ValueError (sys.int_info.str_digits_check_threshold)
	}
	return json.Number(text), nil
}

func hexVal(r rune) int {
	switch {
	case r >= '0' && r <= '9':
		return int(r - '0')
	case r >= 'a' && r <= 'f':
		return int(r-'a') + 10
	case r >= 'A' && r <= 'F':
		return int(r-'A') + 10
	}
	return -1
}

func (p *pyJSONParser) hex4() (rune, bool) {
	if p.i+4 > len(p.s) {
		return 0, false
	}
	v := 0
	for k := range 4 {
		h := hexVal(p.s[p.i+k])
		if h < 0 {
			return 0, false
		}
		v = v<<4 | h
	}
	p.i += 4
	return rune(v), true
}

func (p *pyJSONParser) str() (any, error) {
	var b strings.Builder
	for {
		if p.i >= len(p.s) {
			return nil, errPyJSONDecode
		}
		c := p.s[p.i]
		p.i++
		switch {
		case c == '"':
			return b.String(), nil
		case c < 0x20:
			return nil, errPyJSONDecode // Invalid control character (strict)
		case c != '\\':
			b.WriteRune(c)
			continue
		}
		if p.i >= len(p.s) {
			return nil, errPyJSONDecode
		}
		e := p.s[p.i]
		p.i++
		switch e {
		case '"', '\\', '/':
			b.WriteRune(e)
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'u':
			u, ok := p.hex4()
			if !ok {
				return nil, errPyJSONDecode
			}
			if utf16.IsSurrogate(u) {
				if u < 0xDC00 && p.i+1 < len(p.s) && p.s[p.i] == '\\' && p.s[p.i+1] == 'u' {
					save := p.i
					p.i += 2
					lo, ok := p.hex4()
					if ok && lo >= 0xDC00 && lo <= 0xDFFF {
						b.WriteRune(utf16.DecodeRune(u, lo))
						continue
					}
					p.i = save
				}
				return nil, errPyJSONUnsure // a lone surrogate in a Python str
			}
			b.WriteRune(u)
		default:
			return nil, errPyJSONDecode
		}
	}
}

func (p *pyJSONParser) enter() error {
	p.depth++
	if p.depth > ptJSONMaxDepth {
		return errPyJSONUnsure
	}
	return nil
}

func (p *pyJSONParser) object() (any, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	obj := pyObj{}
	pos := map[string]int{}
	p.ws()
	if p.i < len(p.s) && p.s[p.i] == '}' {
		p.i++
		return obj, nil
	}
	for {
		if p.i >= len(p.s) || p.s[p.i] != '"' {
			return nil, errPyJSONDecode
		}
		p.i++
		kv, err := p.str()
		if err != nil {
			return nil, err
		}
		k := kv.(string)
		p.ws()
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return nil, errPyJSONDecode
		}
		p.i++
		p.ws()
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		if at, dup := pos[k]; dup {
			obj[at].v = v
		} else {
			pos[k] = len(obj)
			obj = append(obj, pyKV{k, v})
		}
		p.ws()
		if p.i >= len(p.s) {
			return nil, errPyJSONDecode
		}
		if p.s[p.i] == '}' {
			p.i++
			return obj, nil
		}
		if p.s[p.i] != ',' {
			return nil, errPyJSONDecode
		}
		p.i++
		p.ws()
	}
}

func (p *pyJSONParser) array() (any, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	arr := []any{}
	p.ws()
	if p.i < len(p.s) && p.s[p.i] == ']' {
		p.i++
		return arr, nil
	}
	for {
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		arr = append(arr, v)
		p.ws()
		if p.i >= len(p.s) {
			return nil, errPyJSONDecode
		}
		if p.s[p.i] == ']' {
			p.i++
			return arr, nil
		}
		if p.s[p.i] != ',' {
			return nil, errPyJSONDecode
		}
		p.i++
		p.ws()
	}
}

// pyDumpsIndent is json.dumps(v, indent=2, ensure_ascii=ea).
func pyDumpsIndent(v any, ea bool) string {
	var b strings.Builder
	pyDumpIndentTo(&b, v, ea, 0)
	return b.String()
}

func pyDumpIndentTo(b *strings.Builder, v any, ea bool, level int) {
	pad := func(n int) { b.WriteByte('\n'); b.WriteString(strings.Repeat("  ", n)) }
	switch x := v.(type) {
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			pyDumpIndentTo(b, e, ea, level+1)
		}
		pad(level)
		b.WriteByte(']')
	case pyObj:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			pyDumpStr(b, kv.k, ea)
			b.WriteString(": ")
			pyDumpIndentTo(b, kv.v, ea, level+1)
		}
		pad(level)
		b.WriteByte('}')
	default:
		pyDumpTo(b, v, ea, false)
	}
}

func pyHeadRunes(s string, n int) string {
	if pyStrLen(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// ptCompressJSON is bash_compress._compress_json; ok=false when this port
// is not sure.
func ptCompressJSON(output string) (string, bool) {
	stripped := pyStrip(output)
	if pyStrLen(stripped) < 500 || !(strings.HasPrefix(stripped, "[") || strings.HasPrefix(stripped, "{")) {
		return output, true
	}
	data, err := pyJSONLoads(pyHeadRunes(stripped, 500_000))
	if err == errPyJSONUnsure {
		return "", false
	}
	if err != nil {
		return output, true
	}
	switch x := data.(type) {
	case []any:
		var rows []pyObj
		for _, r := range x {
			if o, ok := r.(pyObj); ok {
				rows = append(rows, o)
			}
		}
		if len(rows) >= max(3, int(float64(len(x))*0.8)) {
			var cols []string
			seen := map[string]bool{}
			for _, row := range rows {
				for _, kv := range row {
					if !seen[kv.k] {
						seen[kv.k] = true
						cols = append(cols, kv.k)
					}
				}
			}
			if len(cols) > 0 && len(cols) <= 40 {
				cell := func(v any) string {
					s, ok := v.(string)
					if !ok {
						s = pyDumps(v, false, false)
					}
					s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\t", " ")
					if pyStrLen(s) > 100 {
						return string([]rune(s)[:100]) + "…"
					}
					return s
				}
				lines := []string{fmt.Sprintf("JSON array (%d items), columnar (schema-stripped, values preserved):", len(x)),
					"cols: " + strings.Join(cols, ", ")}
				for _, r := range x {
					o, ok := r.(pyObj)
					if !ok {
						lines = append(lines, "- "+cell(r))
						continue
					}
					cells := make([]string, len(cols))
					for i, c := range cols {
						var v any = ""
						for _, kv := range o {
							if kv.k == c {
								v = kv.v
								break
							}
						}
						cells[i] = cell(v)
					}
					lines = append(lines, "- "+strings.Join(cells, " | "))
				}
				result := strings.Join(lines, "\n")
				if pyStrLen(result) <= 8192 && float64(pyStrLen(result)) < float64(pyStrLen(stripped))*(1.0-0.40) {
					return result, true
				}
			}
		}
		if len(x) > 20 {
			first := pyHeadRunes(pyDumpsIndent(x[0], false), 500)
			return fmt.Sprintf("JSON array (%d items), first:\n%s\n... (%d more items)", len(x), first, len(x)-1), true
		}
		return output, true
	case pyObj:
		keys := make([]string, 0, min(50, len(x)))
		for _, kv := range x[:min(50, len(x))] {
			keys = append(keys, kv.k)
		}
		result := fmt.Sprintf("JSON object (%d keys): %s", len(x), strings.Join(keys, ", "))
		if float64(pyStrLen(result)) < float64(pyStrLen(stripped))*0.9 {
			return result, true
		}
	}
	return output, true
}

// ptCompressDockerOutput is bash_compress._compress_docker_output; ok=false
// when this port is not sure.
func ptCompressDockerOutput(output string) (string, bool) {
	stripped := pyStrip(output)
	if strings.HasPrefix(stripped, "[") || strings.HasPrefix(stripped, "{") {
		data, err := pyJSONLoads(pyHeadRunes(stripped, 200_000))
		if err == errPyJSONUnsure {
			return "", false
		}
		if err == nil {
			switch x := data.(type) {
			case []any:
				if len(x) > 0 {
					first := pyHeadRunes(pyDumpsIndent(x[0], true), 500)
					return fmt.Sprintf("[%d items, first:\n%s\n...]", len(x), first), true
				}
			case pyObj:
				keys := make([]string, 0, min(10, len(x)))
				for _, kv := range x[:min(10, len(x))] {
					keys = append(keys, kv.k)
				}
				return fmt.Sprintf("Object with %d keys: %s", len(x), strings.Join(keys, ", ")), true
			}
		}
	}
	return ptCompressLogs(output), true
}
