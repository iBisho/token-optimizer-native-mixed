package main

import (
	"fmt"
	"strings"
	"testing"
)

// Expectations follow CPython's json module (scanner and the pure-Python
// indent encoder).

func TestPyJSONLoadsDumps(t *testing.T) {
	bs := `\`
	src := `{"a": 1, "b": [1.5, -0, 1e400, NaN, -Infinity, 1E2, 2e-7], "a": "x` + bs + `u00E9` + bs + `ud83d` + bs + `ude00` + bs + `/", "c": {}, "d": []}`
	v, err := pyJSONLoads(src)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"a\": \"xé\U0001F600/\",\n  \"b\": [\n    1.5,\n    0,\n    Infinity,\n    NaN,\n    -Infinity,\n    100.0,\n    2e-07\n  ],\n  \"c\": {},\n  \"d\": []\n}"
	if got := pyDumpsIndent(v, false); got != want {
		t.Errorf("indent:\n%s", got)
	}
	if got := pyDumpsIndent(v.(pyObj)[0].v, true); got != `"x`+bs+`u00e9`+bs+`ud83d`+bs+`ude00/"` {
		t.Errorf("ascii: %s", got)
	}
	if got := pyDumps(v.(pyObj)[1].v, false, false); got != "[1.5, 0, Infinity, NaN, -Infinity, 100.0, 2e-07]" {
		t.Errorf("compact: %s", got)
	}
	for _, bad := range []string{`[1,]`, `{"a" 1}`, `[01]`, `[1] x`, "[\"a\x01\"]", `{"a":}`, `[1.]`, `-`, `"\x"`, `{"a":1,}`} {
		if _, err := pyJSONLoads(bad); err != errPyJSONDecode {
			t.Errorf("%q: %v", bad, err)
		}
	}
	for _, unsure := range []string{`"` + bs + `ud800"`, strings.Repeat("[", 300) + strings.Repeat("]", 300), "[" + strings.Repeat("9", 4301) + "]"} {
		if _, err := pyJSONLoads(unsure); err != errPyJSONUnsure {
			t.Errorf("%.20q: %v", unsure, err)
		}
	}
	if v, err := pyJSONLoads(`[1e5, 1.0e-2, 12]`); err != nil || pyDumps(v, false, false) != "[100000.0, 0.01, 12]" {
		t.Errorf("numbers: %v %v", v, err)
	}
}

func TestPtCompressJSONDocker(t *testing.T) {
	var rows []string
	for i := range 40 {
		rows = append(rows, fmt.Sprintf(`{"id": %d, "name": "item-%d", "tags": ["a", "b"]}`, i, i))
	}
	arr := "[" + strings.Join(rows, ", ") + "]"
	got, ok := ptCompressJSON(arr)
	if !ok || !strings.HasPrefix(got, "JSON array (40 items), columnar (schema-stripped, values preserved):\ncols: id, name, tags\n- 0 | item-0 | [\"a\", \"b\"]\n") {
		t.Errorf("json: %.200q", got)
	}
	got, ok = ptCompressDockerOutput("[" + strings.Join(rows[:2], ", ") + "]")
	if !ok || got != "[2 items, first:\n{\n  \"id\": 0,\n  \"name\": \"item-0\",\n  \"tags\": [\n    \"a\",\n    \"b\"\n  ]\n}\n...]" {
		t.Errorf("docker list: %q", got)
	}
	if got, _ := ptCompressDockerOutput(`{"Id": "x", "Name": "y"}`); got != "Object with 2 keys: Id, Name" {
		t.Errorf("docker object: %q", got)
	}
	if got, _ := ptCompressDockerOutput("[not json"); got != "[not json" {
		t.Errorf("docker fallback: %q", got)
	}
}
