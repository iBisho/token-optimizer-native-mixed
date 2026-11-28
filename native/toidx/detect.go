package main

import (
	"bytes"
	"encoding/json"
)

// ---- profile "detect": the five transcript waste detectors ------------------
//
// skills/token-optimizer/scripts/detectors/{retry_churn,tool_cascade,looping,
// bad_decomposition,wasteful_thinking}.py read a transcript in text mode
// (detectors._read_records: universal newlines, errors="replace", json.loads
// per line, JSONDecodeError skipped) and look only at:
//
//	record.type
//	"tool_result":  record.content, record.is_error
//	"assistant":    record.message (a non-dict message makes .get raise),
//	                message.usage (any value; falsy is skipped),
//	                message.content when a list: dict items whose type is
//	                "tool_use", and of those type, name, input (str(input)[:200]
//	                depends on every byte of input, so it is copied raw)
//	"user":         record.message (a non-dict message is read as the content),
//	                message.content when a list: dict items whose type is
//	                "text", and of those type and text; any other content value
//	                as it is
//
// Every other record type is ignored by all five, so it is dropped; the large
// tool_result blocks inside user messages are dropped with it. A line that is
// valid JSON but not an object is kept: json.loads returns it and every
// detector's record.get raises on it, which must still happen.

// detectMaxDepth: deeper lines are copied verbatim, since Python's json
// decoder raises RecursionError (not JSONDecodeError) near its recursion limit.
const detectMaxDepth = 200

func jsonDepthOver(b []byte, limit int) bool {
	depth, inStr, esc := 0, false, false
	for _, c := range b {
		switch {
		case inStr:
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
		case c == '"':
			inStr = true
		case c == '{' || c == '[':
			depth++
			if depth > limit {
				return true
			}
		case c == '}' || c == ']':
			depth--
		}
	}
	return false
}

func projectDetect(line []byte) ([]byte, bool) {
	if textLineUnsafe(line) {
		return verbatim(line)
	}
	body := bytes.TrimRight(line, "\r\n")
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, false // json.loads fails on blank lines: skipped
	}
	if jsonDepthOver(body, detectMaxDepth) {
		return verbatim(line)
	}
	rec, ok := object(body)
	if !ok {
		// Valid JSON that is not an object (the detectors raise on it), or
		// JSON Go rejects and Python may accept (NaN...): Python decides.
		return verbatim(line)
	}
	typ, _ := str(rec["type"])
	switch typ {
	case "tool_result":
		return pick(rec, "type", "content", "is_error").encode(), true
	case "assistant":
		o := obj{{"type", rec["type"]}}
		if m, present := rec["message"]; present {
			msg, isObj := object(m)
			if !isObj {
				return append(o, kv{"message", m}).encode(), true
			}
			slim := pick(msg, "usage")
			if c, ok := msg["content"]; ok && isArray(c) {
				if items, ok := toolUseItems(c, "type", "name", "input"); ok {
					slim = append(slim, kv{"content", items})
				}
			} // non-list content: Python skips the blocks, same as no content
			o = append(o, kv{"message", slim.encode()})
		}
		return o.encode(), true
	case "user":
		o := obj{{"type", rec["type"]}}
		if m, present := rec["message"]; present {
			msg, isObj := object(m)
			if !isObj {
				return append(o, kv{"message", m}).encode(), true
			}
			var slim obj
			if c, ok := msg["content"]; ok {
				slim = append(slim, kv{"content", userTextBlocks(c)})
			}
			o = append(o, kv{"message", slim.encode()})
		}
		return o.encode(), true
	}
	return nil, false
}

func isArray(r raw) bool {
	t := bytes.TrimSpace(r)
	return len(t) > 0 && t[0] == '['
}

// userTextBlocks keeps, of a list, the dict items with type "text" (reduced
// to type and text, in order); any other value is returned as it is.
func userTextBlocks(c raw) raw {
	var blocks []raw
	if !isArray(c) || json.Unmarshal(c, &blocks) != nil {
		return c
	}
	kept := [][]byte{}
	for _, b := range blocks {
		block, ok := object(b)
		if !ok {
			continue
		}
		if t, ok := str(block["type"]); ok && t == "text" {
			kept = append(kept, pick(block, "type", "text").encode())
		}
	}
	return encodeArr(kept)
}
