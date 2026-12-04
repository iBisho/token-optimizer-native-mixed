package main

import "testing"

func TestUPSCasefoldKeys(t *testing.T) {
	same := [][2]string{
		{"C:/Users/Ünal/Проект", "c:/users/ünal/проект"},
		{"Ελληνικά", "ΕΛΛΗΝΙΚΆ"},
		{"Ångström", "ÅNGSTRÖM"},
	}
	for _, p := range same {
		if upsCasefold(p[0]) != upsCasefold(p[1]) {
			t.Errorf("%q and %q should fold alike: %q %q", p[0], p[1], upsCasefold(p[0]), upsCasefold(p[1]))
		}
	}
	if upsCasefold("Ünal") == upsCasefold("Unal") {
		t.Error("ü must not fold to u")
	}
	// The unfolded ASCII letters of a mixed string compare like the ASCII fast path.
	if upsCasefold("DÉ") != upsCasefold("dé") {
		t.Error("mixed ASCII and non-ASCII")
	}
}

func TestUPSCasefoldFullFoldingHandsOff(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("ß must hand off (full case folding)")
		}
	}()
	upsCasefold("Straße")
}
