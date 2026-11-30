package main

// pyn.go: Python numeric semantics for the ported quality scorer
// (skills/token-optimizer/scripts/_measure/quality_archive.py
// compute_quality_score, quality_continuity.continuity and audit.py's window
// helpers), whose result is written with json.dump, so every number must keep
// its Python type and its exact float value.
//
// A pyNum is a Python int or float. The operations keep Python's result type:
// int op int stays int (except "/", which is always a float), any float
// operand makes a float, round(int, n) returns the int unchanged, max/min
// return the chosen operand as it is (max(0, 0.0) is the int 0), sum() starts
// from the int 0 and, once a float shows up, adds the rest with CPython 3.12+'s
// Neumaier compensation. Float arithmetic is done one IEEE operation at a time
// (explicit float64 conversions keep the compiler from fusing a multiply-add).
//
// Whatever this port cannot reproduce exactly (an int that overflows int64 or
// is too large to convert to float exactly, a division by zero that raises in
// Python, a ** whose true value lies too close to a rounding midpoint, a str
// that int()/float() might read differently) panics with ptQUnsure; the
// scorer's entry point recovers it as ok=false and the caller hands the tick
// to Python.

import (
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"
)

// ptQUnsure is the panic value of a hand-off inside the quality scorer.
type ptQUnsure struct{ why string }

func ptQFail(why string) { panic(ptQUnsure{why}) }

// pyNum is a Python int (isF false) or float.
type pyNum struct {
	i   int64
	f   float64
	isF bool
}

func pyI(i int64) pyNum    { return pyNum{i: i} }
func pyFl(f float64) pyNum { return pyNum{f: f, isF: true} }

const pyExactInt = 1 << 53

// float is float(n). Ints beyond 2**53 are refused: their mixed-type
// comparisons and true divisions are exact in Python, not in float64.
func (n pyNum) float() float64 {
	if n.isF {
		return n.f
	}
	if n.i > pyExactInt || n.i < -pyExactInt {
		ptQFail("int beyond 2**53")
	}
	return float64(n.i)
}

// value is the number for pyDumps (int64 or float64).
func (n pyNum) value() any {
	if n.isF {
		return n.f
	}
	return n.i
}

// truthy is bool(n).
func (n pyNum) truthy() bool {
	if n.isF {
		return n.f != 0 // NaN is truthy
	}
	return n.i != 0
}

// str is str(n) (also what an f-string prints).
func (n pyNum) str() string {
	if n.isF {
		return pyFloatStr(n.f)
	}
	return strconv.FormatInt(n.i, 10)
}

func pyAddN(a, b pyNum) pyNum {
	if !a.isF && !b.isF {
		s := a.i + b.i
		if (b.i > 0 && s < a.i) || (b.i < 0 && s > a.i) {
			ptQFail("int overflow")
		}
		return pyI(s)
	}
	return pyFl(float64(a.float() + b.float()))
}

func pySubN(a, b pyNum) pyNum {
	if !a.isF && !b.isF {
		s := a.i - b.i
		if (b.i < 0 && s < a.i) || (b.i > 0 && s > a.i) {
			ptQFail("int overflow")
		}
		return pyI(s)
	}
	return pyFl(float64(a.float() - b.float()))
}

func pyMulN(a, b pyNum) pyNum {
	if !a.isF && !b.isF {
		if a.i == 0 || b.i == 0 {
			return pyI(0)
		}
		p := a.i * b.i
		if p/b.i != a.i || (a.i == -1 && b.i == math.MinInt64) || (b.i == -1 && a.i == math.MinInt64) {
			ptQFail("int overflow")
		}
		return pyI(p)
	}
	return pyFl(float64(a.float() * b.float()))
}

// pyDivN is a / b (true division: always a float; division by zero raises).
func pyDivN(a, b pyNum) pyNum {
	bf := b.float()
	if bf == 0 {
		ptQFail("ZeroDivisionError")
	}
	return pyFl(float64(a.float() / bf))
}

func pyAbsN(a pyNum) pyNum {
	if a.isF {
		return pyFl(math.Abs(a.f))
	}
	if a.i == math.MinInt64 {
		ptQFail("int overflow")
	}
	if a.i < 0 {
		return pyI(-a.i)
	}
	return a
}

// Comparisons: exact for ints, IEEE for floats (NaN compares false).
func pyLT(a, b pyNum) bool {
	if !a.isF && !b.isF {
		return a.i < b.i
	}
	return a.float() < b.float()
}

func pyGT(a, b pyNum) bool { return pyLT(b, a) }

func pyLE(a, b pyNum) bool {
	if !a.isF && !b.isF {
		return a.i <= b.i
	}
	return a.float() <= b.float()
}

func pyGE(a, b pyNum) bool { return pyLE(b, a) }

// pyMaxN is max(a, b): b only when b > a (so ties and NaN keep a).
func pyMaxN(a, b pyNum) pyNum {
	if pyGT(b, a) {
		return b
	}
	return a
}

// pyMinN is min(a, b): b only when b < a.
func pyMinN(a, b pyNum) pyNum {
	if pyLT(b, a) {
		return b
	}
	return a
}

// pyRoundN is round(a, nd): an int comes back unchanged; a float is rounded
// correctly (half to even on its exact binary value), like CPython's
// dtoa-based float.__round__.
func pyRoundN(a pyNum, nd int) pyNum {
	if !a.isF {
		return a
	}
	if math.IsInf(a.f, 0) || math.IsNaN(a.f) {
		ptQFail("round of a non-finite float")
	}
	v, err := strconv.ParseFloat(strconv.FormatFloat(a.f, 'f', nd, 64), 64)
	if err != nil {
		ptQFail("round")
	}
	return pyFl(v)
}

// pyRound0 is round(a) (no ndigits): an int, half to even.
func pyRound0(a pyNum) int64 {
	if !a.isF {
		return a.i
	}
	r := math.RoundToEven(a.f)
	if math.IsNaN(r) || r >= 9.2e18 || r <= -9.2e18 {
		ptQFail("round of a float outside int64")
	}
	return int64(r)
}

// pyTruncInt is int(f) of a finite float (truncation toward zero).
func pyTruncInt(f float64) int64 {
	t := math.Trunc(f)
	if math.IsNaN(t) || t >= 9.2e18 || t <= -9.2e18 {
		ptQFail("int() of a float outside int64")
	}
	return int64(t)
}

// pySumN is sum(items) with the default start 0 (CPython 3.12+): ints are
// added exactly; the first float switches to float addition and every later
// item is added with Neumaier's compensation, folded in at the end when it is
// finite and non-zero.
func pySumN(items ...pyNum) pyNum {
	acc := pyI(0)
	k := 0
	for ; k < len(items) && !items[k].isF; k++ {
		acc = pyAddN(acc, items[k])
	}
	if k == len(items) {
		return acc
	}
	hi := pyAddN(acc, items[k]).f
	lo := 0.0
	for _, it := range items[k+1:] {
		x := it.float()
		t := hi + x
		if math.Abs(hi) >= math.Abs(x) {
			lo += float64(hi-t) + x
		} else {
			lo += float64(x-t) + hi
		}
		hi = t
	}
	if lo != 0 && !math.IsInf(lo, 0) && !math.IsNaN(lo) {
		return pyFl(hi + lo)
	}
	return pyFl(hi)
}

// pySliceTailStart is the start index of lst[-n:] for len(lst) == length.
func pySliceTailStart(length int, n int64) int {
	start := -n
	if start < 0 {
		start += int64(length)
		if start < 0 {
			start = 0
		}
	}
	if start > int64(length) {
		start = int64(length)
	}
	return int(start)
}

// ---- str() / format() -------------------------------------------------------

// pyFormatG is format(f, "g"): 6 significant digits, trailing zeros and a
// bare point removed, scientific notation when the exponent is < -4 or >= 6.
func pyFormatG(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case f == 0:
		if math.Signbit(f) {
			return "-0"
		}
		return "0"
	}
	e := strconv.FormatFloat(f, 'e', 5, 64)
	mant, expS, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expS)
	trim := func(s string) string {
		if strings.Contains(s, ".") {
			s = strings.TrimRight(s, "0")
			s = strings.TrimSuffix(s, ".")
		}
		return s
	}
	if exp < -4 || exp >= 6 {
		sign := "+"
		if exp < 0 {
			sign, exp = "-", -exp
		}
		es := strconv.Itoa(exp)
		if len(es) < 2 {
			es = "0" + es
		}
		return trim(mant) + "e" + sign + es
	}
	return trim(strconv.FormatFloat(f, 'f', 5-exp, 64))
}

// pyReprStr is repr(s) for a str of printable ASCII plus \t \n \r and other
// control characters; non-ASCII (whose isprintable() this port does not
// judge) is refused.
func pyReprStr(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ptQFail("repr of a non-ASCII str")
		}
	}
	q := byte('\'')
	if strings.IndexByte(s, '\'') >= 0 && strings.IndexByte(s, '"') < 0 {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == q || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c == '\t':
			b.WriteString(`\t`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c < 0x20 || c == 0x7f:
			b.WriteString(`\x`)
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0xF])
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// ---- int() / float() of a str or a JSON value ----------------------------------

func ptQASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// pyIntStr is int(s) for a str: valid=false where Python raises ValueError,
// sure=false where this port cannot tell (non-ASCII digits or spaces left
// after strip, a value outside int64).
func pyIntStr(s string) (v int64, valid, sure bool) {
	s = pyStrip(s)
	if !ptQASCII(s) {
		return 0, false, false
	}
	body := s
	if body != "" && (body[0] == '+' || body[0] == '-') {
		body = body[1:]
	}
	if body == "" || body[0] == '_' || body[len(body)-1] == '_' || strings.Contains(body, "__") {
		return 0, false, true
	}
	for i := 0; i < len(body); i++ {
		if c := body[i]; c != '_' && (c < '0' || c > '9') {
			return 0, false, true
		}
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 10, 64)
	if err != nil {
		return 0, true, false // out of int64 range: valid in Python
	}
	return n, true, true
}

var ptQFloatRe = mustPy(`^[+-]?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`, 0)

// pyParseFloatStr is float(s) for a str (valid=false: ValueError; sure=false:
// non-ASCII or underscores, which this port does not judge).
func pyParseFloatStr(s string) (f float64, valid, sure bool) {
	s = pyStrip(s)
	if !ptQASCII(s) || strings.Contains(s, "_") {
		return 0, false, false
	}
	low := strings.ToLower(s)
	body := strings.TrimLeft(low, "+-")
	if len(low)-len(body) <= 1 {
		neg := strings.HasPrefix(low, "-")
		switch body {
		case "inf", "infinity":
			if neg {
				return math.Inf(-1), true, true
			}
			return math.Inf(1), true, true
		case "nan":
			return math.NaN(), true, true
		}
	}
	if pyMatch(ptQFloatRe, s) == nil {
		return 0, false, true
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); !ok || ne.Err != strconv.ErrRange {
			return 0, false, false
		}
	}
	return v, true, true
}

// Results of pyFloatAny.
const (
	pyFloatOK = iota
	pyFloatTypeError
	pyFloatValueError
)

// pyFloatAny is float(v) for a decoded JSON value (pyJSONLoads types plus
// Go ints): its value, or which exception Python raises. An OverflowError
// (an int too large for a float) or a str this port cannot judge panics.
func pyFloatAny(v any) (float64, int) {
	switch x := v.(type) {
	case nil, []any, pyObj, map[string]any:
		return 0, pyFloatTypeError
	case bool:
		if x {
			return 1, pyFloatOK
		}
		return 0, pyFloatOK
	case int:
		return pyI(int64(x)).float(), pyFloatOK
	case int64:
		return pyI(x).float(), pyFloatOK
	case float64:
		return x, pyFloatOK
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				ptQFail("float() of a huge int")
			}
			return pyI(n).float(), pyFloatOK
		}
		return pyFloatOf(x), pyFloatOK
	case string:
		f, valid, sure := pyParseFloatStr(x)
		if !sure {
			ptQFail("float() of an unusual str")
		}
		if !valid {
			return 0, pyFloatValueError
		}
		return f, pyFloatOK
	}
	ptQFail("float() of an unexpected type")
	return 0, 0
}

// ptQNumOf is v as a Python number when isinstance(v, (int, float)) holds
// (bool counts as the int 0/1); ok=false for any other type. Ints outside
// int64 panic (their arithmetic is not reproduced).
func ptQNumOf(v any) (pyNum, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return pyI(1), true
		}
		return pyI(0), true
	case int:
		return pyI(int64(x)), true
	case int64:
		return pyI(x), true
	case float64:
		return pyFl(x), true
	case pyNum:
		return x, true
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				ptQFail("int outside int64")
			}
			return pyI(n), true
		}
		return pyFl(pyFloatOf(x)), true
	}
	return pyNum{}, false
}

// ptQMustNum is ptQNumOf for a value Python does arithmetic on: anything that
// is not a number would raise (TypeError) and crash the scorer.
func ptQMustNum(v any) pyNum {
	n, ok := ptQNumOf(v)
	if !ok {
		ptQFail("arithmetic on a non-number")
	}
	return n
}

// ptQTruthy is bool(v) for the values the scorer handles.
func ptQTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case pyNum:
		return x.truthy()
	case json.Number:
		return pyTruthy(x)
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	case pyObj:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	ptQFail("truth value of an unexpected type")
	return false
}

// ptQStr is str(v) for a scalar (containers panic: their repr is not ported).
func ptQStr(v any) string {
	switch x := v.(type) {
	case float64:
		return pyFloatStr(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case pyNum:
		return x.str()
	}
	s, ok := pyStrScalar(v)
	if !ok {
		ptQFail("str() of a container")
	}
	return s
}

// ---- pow ------------------------------------------------------------------------

// ptPyPow is x ** y for floats, x > 0, as CPython computes it (the C library
// pow, not Go's math.Pow, which differs in the last bit for most inputs): the
// correctly rounded value. When the true value lies within ptPowMargin ulp of
// a rounding midpoint the C library may pick the other neighbour, so that
// case is refused.
func ptPyPow(x, y float64) float64 {
	switch {
	case y == 0 || x == 1:
		return 1
	case !(x > 0) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0):
		ptQFail("pow outside the supported domain")
	}
	if y == 1 {
		return x
	}
	f, margin := ptPowCR(x, y)
	if margin < ptPowMargin {
		ptQFail("pow too close to a rounding midpoint")
	}
	return f
}

// ptPowMargin is how far (in ulps) the true value of x ** y must lie from the
// midpoint between two floats before this port trusts the C library to round
// it the same way. Measured against CPython 3.15 / UCRT pow on 67,000 inputs
// (0.9 ** y and (c / 200000) ** 1.3): it disagreed with the correctly rounded
// value 31 times, always within 0.0019 ulp of a midpoint. 0.01 keeps a 5x
// margin and hands off about 2% of exponents.
const ptPowMargin = 0.01

// ptPowCR is the correctly rounded x ** y (x > 0) and the distance, in ulps,
// of the true value from the nearest rounding midpoint (0.5 when the true
// value is a float).
func ptPowCR(x, y float64) (float64, float64) {
	z := ptBigLog(x)
	z.Mul(z, ptBF(y))
	res := ptBigExp(z)
	f, _ := res.Float64()
	if f == 0 || math.IsInf(f, 0) || f < 0x1p-1022 || f > 0x1p1000 {
		ptQFail("pow result out of the normal range")
	}
	nb := math.Nextafter(f, math.Inf(-1))
	if res.Cmp(ptBF(f)) > 0 {
		nb = math.Nextafter(f, math.Inf(1))
	}
	mid := ptBF(f)
	mid.Add(mid, ptBF(nb))
	mid.SetMantExp(mid, -1)
	dist := ptBF(0).Sub(res, mid)
	dist.Abs(dist)
	ulp := ptBF(0).Sub(ptBF(nb), ptBF(f))
	ulp.Abs(ulp)
	margin, _ := dist.Quo(dist, ulp).Float64()
	return f, margin
}

const ptPowPrec = 384

func ptBF(x float64) *big.Float { return new(big.Float).SetPrec(ptPowPrec).SetFloat64(x) }

func ptBigInt(n int64) *big.Float { return new(big.Float).SetPrec(ptPowPrec).SetInt64(n) }

// ptBigAtanh sums atanh(s) = s + s^3/3 + s^5/5 + ... for |s| <= 1/3.
func ptBigAtanh(s *big.Float) *big.Float {
	sum := new(big.Float).SetPrec(ptPowPrec).Set(s)
	if s.Sign() == 0 {
		return sum
	}
	s2 := new(big.Float).SetPrec(ptPowPrec).Mul(s, s)
	pw := new(big.Float).SetPrec(ptPowPrec).Set(s)
	for k := int64(1); k < 4000; k++ {
		pw.Mul(pw, s2)
		t := new(big.Float).SetPrec(ptPowPrec).Quo(pw, ptBigInt(2*k+1))
		sum.Add(sum, t)
		if t.Sign() == 0 || t.MantExp(nil) < sum.MantExp(nil)-ptPowPrec-8 {
			break
		}
	}
	return sum
}

var ptBigLn2 = sync.OnceValue(func() *big.Float {
	third := new(big.Float).SetPrec(ptPowPrec).Quo(ptBigInt(1), ptBigInt(3))
	r := ptBigAtanh(third)
	return r.Mul(r, ptBigInt(2))
})

// ptBigLog is ln(x) for a positive finite float, to about ptPowPrec bits.
func ptBigLog(x float64) *big.Float {
	m, e := math.Frexp(x) // x = m * 2**e, 0.5 <= m < 1
	if m < math.Sqrt2/2 {
		m *= 2
		e--
	}
	mf := ptBF(m)
	num := new(big.Float).SetPrec(ptPowPrec).Sub(mf, ptBigInt(1))
	den := new(big.Float).SetPrec(ptPowPrec).Add(mf, ptBigInt(1))
	r := ptBigAtanh(num.Quo(num, den))
	r.Mul(r, ptBigInt(2))
	l2 := new(big.Float).SetPrec(ptPowPrec).Mul(ptBigLn2(), ptBigInt(int64(e)))
	return r.Add(r, l2)
}

// ptBigExp is e**z for |z| < 2**20.
func ptBigExp(z *big.Float) *big.Float {
	qf, _ := new(big.Float).SetPrec(ptPowPrec).Quo(z, ptBigLn2()).Float64()
	if math.Abs(qf) > 1<<20 {
		ptQFail("exp argument out of range")
	}
	k := math.Round(qf)
	r := new(big.Float).SetPrec(ptPowPrec).Mul(ptBigLn2(), ptBF(k))
	r.Sub(z, r)
	const halvings = 24
	r.SetMantExp(r, -halvings)
	sum := ptBigInt(1)
	term := ptBigInt(1)
	for n := int64(1); n < 400; n++ {
		term.Mul(term, r)
		term.Quo(term, ptBigInt(n))
		sum.Add(sum, term)
		if term.Sign() == 0 || term.MantExp(nil) < -ptPowPrec-8 {
			break
		}
	}
	for range halvings {
		sum.Mul(sum, sum)
	}
	return sum.SetMantExp(sum, int(k))
}
