package main

import (
	"fmt"
	"strings"
	"testing"
)

// Expectations traced by hand through bash_compress's listing handlers.

func TestPtLsEntryName(t *testing.T) {
	cases := map[string]string{
		"-rw-r--r--  1 dev staff  97 Nov 29 10:00 My Doc.txt": "My Doc.txt",
		"lrwxrwxrwx 1 a b 4 Nov 29 10:00 link -> target":      "link",
		"plain name  ": "plain name",
		"-rw-r--r--  1 dev staff  97 Nov 29 10:00 trailing   ": "trailing",
	}
	for in, want := range cases {
		if got := ptLsEntryName(in); got != want {
			t.Errorf("%q: %q want %q", in, got, want)
		}
	}
	if got := pySplitWSMax("  a b  c d  ", 2); strings.Join(got, "|") != "a|b|c d  " {
		t.Errorf("split: %q", got)
	}
}

func TestPtListingHandlers(t *testing.T) {
	for line, want := range map[string]int{"│   └── x": 2, "    │   └── y": 3, "root": 0, "├── a": 1, "": 0} {
		if got := ptTreeLineDepth(line); got != want {
			t.Errorf("depth %q: %d", line, got)
		}
	}
	logs := strings.Repeat("same\n", 20) + "d0\nd1\nd2\nd3\nd4\n"
	if got := ptCompressLogs(logs); got != "same  (x20)\nd0\nd1\nd2\nd3\nd4" {
		t.Errorf("logs: %q", got)
	}
	var disk, wantDisk []string
	for i := range 20 {
		disk = append(disk, fmt.Sprintf("l%d", i))
	}
	wantDisk = append(append(append(wantDisk, disk[:3]...), "... (12 entries omitted, lines 4-15)"), disk[15:]...)
	if got := ptCompressDiskStats(strings.Join(disk, "\n")); got != strings.Join(wantDisk, "\n") {
		t.Errorf("disk: %q", got)
	}
	docker := "CONTAINER ID   IMAGE   NAMES\n"
	var names []string
	for i := range 25 {
		docker += fmt.Sprintf("abc%d img name_%d\n", i, i)
		if i >= 10 {
			names = append(names, fmt.Sprintf("name_%d", i))
		}
	}
	got := ptCompressList(docker)
	lines := strings.Split(got, "\n")
	if len(lines) != 12 || lines[11] != "... plus 15 more entries (names only; a name not listed is not present): "+strings.Join(names, ", ") {
		t.Errorf("docker ps: %q", got)
	}
	if out, ok := ptCompressProgress(strings.Repeat("#5 sha256:abc 1.2MB / 3MB\n", 20) + "#5 DONE 0.3s\nnaming to docker.io/x\n"); !ok ||
		out != "#5 DONE 0.3s\nnaming to docker.io/x" {
		t.Errorf("progress: %q", out)
	}
}
