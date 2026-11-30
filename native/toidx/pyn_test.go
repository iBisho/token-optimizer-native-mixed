package main

import (
	"math"
	"testing"
)

// ptQRecovers reports whether f panicked with ptQUnsure.
func ptQRecovers(f func()) (unsure bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(ptQUnsure); !ok {
				panic(r)
			}
			unsure = true
		}
	}()
	f()
	return false
}

func TestPynTypesFollowPython(t *testing.T) {
	// max(0, min(100, 100 - 0.0 * 100)): min keeps the int 100 (100.0 is not < 100).
	if got := pyMaxN(pyI(0), pyMinN(pyI(100), pySubN(pyI(100), pyMulN(pyFl(0), pyI(100))))); got.isF || got.i != 100 {
		t.Fatalf("got %+v, want int 100", got)
	}
	// max(0, 0.0) keeps the int 0.
	if got := pyMaxN(pyI(0), pyFl(0)); got.isF {
		t.Fatalf("max(0, 0.0) = %+v, want int 0", got)
	}
	// max(.25, nan) keeps .25; min(1.0, nan) keeps 1.0.
	if got := pyMaxN(pyFl(.25), pyFl(math.NaN())); got.f != .25 {
		t.Fatalf("max(.25, nan) = %v", got.f)
	}
	if got := pyMinN(pyFl(1), pyFl(math.NaN())); got.f != 1 {
		t.Fatalf("min(1.0, nan) = %v", got.f)
	}
	if got := pyDivN(pyI(1), pyI(4)); !got.isF || got.f != 0.25 {
		t.Fatalf("1/4 = %+v", got)
	}
	if !ptQRecovers(func() { pyDivN(pyI(1), pyI(0)) }) {
		t.Fatal("1/0 must hand off")
	}
	if !ptQRecovers(func() { pyMulN(pyI(math.MaxInt64), pyI(2)) }) {
		t.Fatal("int overflow must hand off")
	}
	if got := pyRoundN(pyI(100), 1); got.isF || got.i != 100 {
		t.Fatalf("round(100, 1) = %+v", got)
	}
}

func TestPynRound(t *testing.T) {
	for _, c := range []struct {
		x    float64
		nd   int
		want string
	}{
		{2.675, 2, "2.67"}, {0.125, 2, "0.12"}, {0.375, 2, "0.38"}, {13.636363636363635, 1, "13.6"},
		{-0.04, 1, "-0.0"}, {3.0500000000000003, 1, "3.1"}, {64.17731420550001, 1, "64.2"}, {1e20, 1, "1e+20"},
	} {
		if got := pyFloatStr(pyRoundN(pyFl(c.x), c.nd).f); got != c.want {
			t.Errorf("round(%v, %d) = %s, want %s", c.x, c.nd, got, c.want)
		}
	}
	for _, c := range []struct {
		x    float64
		want int64
	}{{0.5, 0}, {1.5, 2}, {2.5, 2}, {-2.5, -2}, {76.5, 76}, {52.7664, 53}, {60.00000000000001, 60}} {
		if got := pyRound0(pyFl(c.x)); got != c.want {
			t.Errorf("round(%v) = %d, want %d", c.x, got, c.want)
		}
	}
}

func TestPynSumIsNeumaier(t *testing.T) {
	tenths := make([]pyNum, 10)
	for i := range tenths {
		tenths[i] = pyFl(0.1)
	}
	if got := pySumN(tenths...); got.f != 1.0 {
		t.Fatalf("sum([0.1]*10) = %v, want 1.0 (CPython 3.12+)", got.f)
	}
	if got := pySumN(pyFl(1e100), pyFl(1.0), pyFl(-1e100), pyFl(1.0)); got.f != 2.0 {
		t.Fatalf("sum([1e100, 1.0, -1e100, 1.0]) = %v, want 2.0", got.f)
	}
	if got := pySumN(pyI(2), pyI(3)); got.isF || got.i != 5 {
		t.Fatalf("int sum = %+v", got)
	}
	if got := pySumN(); got.isF || got.i != 0 {
		t.Fatalf("sum([]) = %+v, want int 0", got)
	}
	// 100 * (5/7) + 100 * (2/7) and the session-efficiency sum of the
	// quality scorer, checked against CPython 3.15.
	if got := pySumN(pyMulN(pyI(100), pyFl(5.0/7.0)), pyMulN(pyI(100), pyFl(2.0/7.0))); pyFloatStr(got.f) != "100.0" {
		t.Fatalf("got %v", got.f)
	}
	se := pySumN(pyMulN(pyFl(33.3), pyFl(0.30)), pyMulN(pyI(0), pyFl(0.30)), pyMulN(pyI(80), pyFl(0.20)), pyMulN(pyFl(50.0), pyFl(0.20)))
	if pyFloatStr(se.f) != "35.989999999999995" {
		t.Fatalf("session efficiency sum = %s", pyFloatStr(se.f))
	}
}

func TestPynFormatG(t *testing.T) {
	for _, c := range []struct {
		f    float64
		want string
	}{
		{50, "50"}, {50.5, "50.5"}, {12.5, "12.5"}, {12.345678, "12.3457"}, {99.9999999, "100"},
		{70, "70"}, {1e-5, "1e-05"}, {1234567, "1.23457e+06"}, {0.0001, "0.0001"}, {123456, "123456"},
	} {
		if got := pyFormatG(c.f); got != c.want {
			t.Errorf("format(%v, 'g') = %s, want %s", c.f, got, c.want)
		}
	}
}

func TestPynReprStr(t *testing.T) {
	for in, want := range map[string]string{
		"banana": "'banana'", "it's": `"it's"`, `a'b"c`: `'a\'b"c'`, "a\nb\\": `'a\nb\\'`, "\x01": `'\x01'`,
	} {
		if got := pyReprStr(in); got != want {
			t.Errorf("repr(%q) = %s, want %s", in, got, want)
		}
	}
	if !ptQRecovers(func() { pyReprStr("é") }) {
		t.Fatal("non-ASCII repr must hand off")
	}
}

func TestPynIntAndFloatOfStr(t *testing.T) {
	for _, c := range []struct {
		s           string
		v           int64
		valid, sure bool
	}{
		{"  42 ", 42, true, true}, {"+7", 7, true, true}, {"-0", 0, true, true}, {"1_000", 1000, true, true},
		{"007", 7, true, true}, {"1__0", 0, false, true}, {"_1", 0, false, true}, {"1_", 0, false, true},
		{"0x10", 0, false, true}, {"", 0, false, true}, {"abc", 0, false, true}, {"٥", 0, false, false},
		{"99999999999999999999", 0, true, false},
	} {
		v, valid, sure := pyIntStr(c.s)
		if v != c.v || valid != c.valid || sure != c.sure {
			t.Errorf("int(%q) = %d %v %v, want %d %v %v", c.s, v, valid, sure, c.v, c.valid, c.sure)
		}
	}
	for _, c := range []struct {
		s           string
		v           float64
		valid, sure bool
	}{
		{" 16.5 ", 16.5, true, true}, {"1e3", 1000, true, true}, {".5", .5, true, true}, {"5.", 5, true, true},
		{"abc", 0, false, true}, {"1_0", 0, false, false}, {"1e999", math.Inf(1), true, true},
		{"-Infinity", math.Inf(-1), true, true}, {"1.2.3", 0, false, true},
	} {
		v, valid, sure := pyParseFloatStr(c.s)
		if v != c.v || valid != c.valid || sure != c.sure {
			t.Errorf("float(%q) = %v %v %v, want %v %v %v", c.s, v, valid, sure, c.v, c.valid, c.sure)
		}
	}
	if f, res := pyFloatAny(nil); res != pyFloatTypeError || f != 0 {
		t.Fatal("float(None) is a TypeError")
	}
	if f, res := pyFloatAny(true); res != pyFloatOK || f != 1 {
		t.Fatal("float(True) is 1.0")
	}
}

// Reference values: CPython 3.15 on Windows (UCRT pow), repr of x ** y.
func TestPynPowMatchesCPython(t *testing.T) {
	for _, c := range []struct {
		x, y float64
		want string
	}{
		{0.9, 0.5, "0.9486832980505138"}, {0.9, 0.75, "0.9240210864723069"}, {0.9, 1, "0.9"},
		{0.9, 1.5, "0.8538149682454624"}, {0.9, 2, "0.81"}, {0.9, 3, "0.7290000000000001"},
		{0.9, 5, "0.5904900000000001"}, {0.9, 10, "0.3486784401000001"}, {0.9, 20, "0.12157665459056935"},
		{0.9, 1000, "1.7478712517226947e-46"}, {0.5, 1.3, "0.40612619817811774"},
		{0.75, 1.3, "0.6879860659818012"}, {5, 1.3, "8.103282983463814"}, {10, 1.3, "19.952623149688797"},
		{0.9, 0, "1.0"}, {1, 1.3, "1.0"},
	} {
		if got := pyFloatStr(ptPyPow(c.x, c.y)); got != c.want {
			t.Errorf("%v ** %v = %s, want %s", c.x, c.y, got, c.want)
		}
	}
	// 0.9 ** 342.5: UCRT returns the float on the other side of a midpoint
	// 0.0002 ulp away; this port must hand off rather than guess.
	if !ptQRecovers(func() { ptPyPow(0.9, 342.5) }) {
		t.Fatal("a near-midpoint pow must hand off")
	}
}
