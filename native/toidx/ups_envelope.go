package main

// ups_envelope.go: the stdout envelope of the UserPromptSubmit runner
// (_measure/continuity.py _collapse_hook_stdout / _emit_hook_stdout_envelope
// with event "UserPromptSubmit"): every subcommand's stdout folded into at
// most one host-valid JSON object.

import (
	"strings"
)

const upsEvent = "UserPromptSubmit"

// upsSanitize is _sanitize_hook_output_payload(obj, event): ok=false for None.
func upsSanitize(obj pyObj) (pyObj, bool) {
	out := pyObj{}
	for _, key := range []string{"continue", "stopReason", "suppressOutput", "systemMessage"} {
		v, has := pyObjGet(obj, key)
		if !has {
			continue
		}
		switch key {
		case "continue", "suppressOutput":
			if b, isBool := v.(bool); isBool {
				out = pyObjSet(out, key, b)
			}
		default:
			if s, isStr := v.(string); isStr {
				out = pyObjSet(out, key, s)
			}
		}
	}
	if hso, isObj := ptQGet(obj, "hookSpecificOutput", nil).(pyObj); isObj {
		clean := pyObj{{"hookEventName", upsEvent}}
		if ctx, isStr := ptQGet(hso, "additionalContext", nil).(string); isStr && pyStrip(ctx) != "" {
			clean = pyObjSet(clean, "additionalContext", ctx)
		}
		out = pyObjSet(out, "hookSpecificOutput", clean)
	}
	return out, len(out) > 0
}

// upsCollapse is _collapse_hook_stdout(text, "UserPromptSubmit"): ok=false
// for None (nothing to print).
func upsCollapse(text string) (pyObj, bool) {
	text = pyStrip(text)
	if text == "" {
		return nil, false
	}
	whole, err := pyJSONLoads(text)
	if err == errPyJSONUnsure {
		ptQFail("hook stdout JSON this port cannot judge")
	}
	if err == nil {
		if obj, isObj := whole.(pyObj); isObj {
			return upsSanitize(obj)
		}
	}

	var plain, systemMessages, contexts []string
	carried := pyObj{}
	flush := func() {
		if t := pyStrip(strings.Join(plain, "\n")); t != "" {
			contexts = append(contexts, t)
		}
		plain = nil
	}
	for _, line := range pySplitlines(text) {
		stripped := pyStrip(line)
		if stripped == "" {
			continue
		}
		var obj pyObj
		if stripped[0] == '{' || stripped[0] == '[' {
			v, err := pyJSONLoads(stripped)
			if err == errPyJSONUnsure {
				ptQFail("hook stdout JSON this port cannot judge")
			}
			if o, isObj := v.(pyObj); err == nil && isObj {
				obj = o
			}
		}
		if obj == nil {
			plain = append(plain, line)
			continue
		}
		flush()
		if msg, isStr := ptQGet(obj, "systemMessage", nil).(string); isStr && pyStrip(msg) != "" {
			systemMessages = append(systemMessages, pyStrip(msg))
		}
		if hso, isObj := ptQGet(obj, "hookSpecificOutput", nil).(pyObj); isObj {
			if ctx, isStr := ptQGet(hso, "additionalContext", nil).(string); isStr && pyStrip(ctx) != "" {
				contexts = append(contexts, pyStrip(ctx))
			}
		}
		for _, key := range []string{"continue", "stopReason", "suppressOutput"} {
			v, has := pyObjGet(obj, key)
			if !has {
				continue
			}
			if _, done := pyObjGet(carried, key); done {
				continue
			}
			switch key {
			case "continue", "suppressOutput":
				if b, isBool := v.(bool); isBool {
					carried = append(carried, pyKV{key, b})
				}
			default:
				if s, isStr := v.(string); isStr {
					carried = append(carried, pyKV{key, s})
				}
			}
		}
	}
	flush()

	payload := carried
	if len(systemMessages) > 0 {
		payload = append(payload, pyKV{"systemMessage", strings.Join(systemMessages, "\n\n")})
	}
	if len(contexts) > 0 {
		payload = append(payload, pyKV{"hookSpecificOutput", pyObj{
			{"hookEventName", upsEvent},
			{"additionalContext", strings.Join(contexts, "\n\n")},
		}})
	}
	if len(payload) == 0 {
		return nil, false
	}
	if _, has := pyObjGet(payload, "continue"); !has {
		payload = append(payload, pyKV{"continue", true})
	}
	return payload, true
}

// upsEnvelope is _emit_stdout_envelope: the buffers joined by newlines, then
// printed as one JSON line (print adds "\n").
func upsEnvelope(bufs []string) string {
	var parts []string
	for _, b := range bufs {
		if b != "" && pyStrip(b) != "" {
			parts = append(parts, b)
		}
	}
	combined := strings.Join(parts, "\n")
	if pyStrip(combined) == "" {
		return ""
	}
	payload, ok := upsCollapse(combined)
	if !ok {
		return ""
	}
	return pyDumps(payload, true, false) + "\n"
}
