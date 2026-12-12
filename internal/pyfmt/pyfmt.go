// Package pyfmt copies the CPython 3.12 rules for numbers and text that the
// print payload depends on. layerdeck_print.py is the reference: the Go
// binary must send the same figures, and layer_g is rounded to 0.01 g, so a
// difference in the last bit of a sum can move a figure by a hundredth.
package pyfmt

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ASCIISpace is the whitespace of Python's bytes.split() and bytes.strip().
const ASCIISpace = " \t\n\r\v\f"

// IsASCIISpace reports whether r is in ASCIISpace.
func IsASCIISpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f'
}

// Round is Python's round(x, n) for a float. CPython converts x to the
// nearest decimal with n places (exact value, ties to even) and reads it
// back. strconv does the same correctly rounded conversion.
func Round(x float64, n int) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	v, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', n, 64), 64)
	return v
}

// Sum is CPython 3.12's sum() over floats: Neumaier's compensated
// summation (builtin_sum_impl). The compensation is added at the end only
// when it is finite and non-zero.
func Sum(xs []float64) float64 {
	f, c := 0.0, 0.0
	for _, x := range xs {
		t := f + x
		if math.Abs(f) >= math.Abs(x) {
			c += (f - t) + x
		} else {
			c += (x - t) + f
		}
		f = t
	}
	if c != 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
		f += c
	}
	return f
}

// SplitLines is Python's str.splitlines(): it splits on \n, \r, \r\n, \v,
// \f, \x1c, \x1d, \x1e, \x85, \u2028 and \u2029, and gives no empty last
// line.
func SplitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
			out = append(out, s[start:i])
			i += size
			start = i
			continue
		case '\r':
			out = append(out, s[start:i])
			i += size
			if i < len(s) && s[i] == '\n' {
				i++
			}
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func isPySpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// Strip is Python's str.strip() with no argument.
func Strip(s string) string {
	return strings.TrimFunc(s, isPySpace)
}

// Decode is bytes.decode("utf-8", errors="replace"). Like CPython, it puts
// one U+FFFD in place of each maximal subpart of an ill-formed sequence: a
// truncated "\xe2\x82" is one U+FFFD, a surrogate "\xed\xa0\x80" three.
func Decode(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b) + 8)
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size == 1 {
			sb.WriteRune(utf8.RuneError)
			size = maximalSubpart(b)
		} else {
			sb.Write(b[:size])
		}
		b = b[size:]
	}
	return sb.String()
}

// maximalSubpart is the length of the ill-formed sequence at the start of
// b: its lead byte and the following bytes that could still begin a valid
// sequence (Table 3-7 of the Unicode standard). A byte that cannot lead a
// sequence is a subpart of its own.
func maximalSubpart(b []byte) int {
	lo, hi, need := byte(0x80), byte(0xBF), 0
	switch c := b[0]; {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c == 0xE0:
		lo, need = 0xA0, 2
	case c == 0xED:
		hi, need = 0x9F, 2
	case c >= 0xE1 && c <= 0xEF:
		need = 2
	case c == 0xF0:
		lo, need = 0x90, 3
	case c >= 0xF1 && c <= 0xF3:
		need = 3
	case c == 0xF4:
		hi, need = 0x8F, 3
	default:
		return 1
	}
	n := 1
	for n <= need && n < len(b) && b[n] >= lo && b[n] <= hi {
		lo, hi = 0x80, 0xBF
		n++
	}
	return n
}

var errHexFloat = errors.New("hexadecimal floats are not Python floats")

// ParseFloat is Python's float(str). As CPython does, it first turns each
// non-ASCII decimal digit into its ASCII digit and each non-ASCII space into
// a space, and refuses any other non-ASCII character. It then strips ASCII
// whitespace (not the \x1c-\x1f that str.strip() also removes), allows "_"
// only between two digits, takes "inf", "infinity" and "nan" with a sign in
// any case, gives ±inf for a number past the float range, and refuses
// hexadecimal floats.
func ParseFloat(s string) (float64, error) {
	bad := &strconv.NumError{Func: "ParseFloat", Num: s, Err: strconv.ErrSyntax}
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r < utf8.RuneSelf:
			sb.WriteRune(r)
		case unicode.IsSpace(r):
			sb.WriteByte(' ')
		case unicode.Is(unicode.Nd, r):
			sb.WriteByte(byte('0' + digitValue(r)))
		default:
			return 0, bad
		}
	}
	t := strings.Trim(sb.String(), ASCIISpace)
	if strings.Contains(t, "_") {
		var ok bool
		if t, ok = dropUnderscores(t); !ok {
			return 0, bad
		}
	}
	unsigned := strings.TrimPrefix(strings.TrimPrefix(t, "+"), "-")
	if strings.HasPrefix(strings.ToLower(unsigned), "0x") {
		return 0, errHexFloat
	}
	if strings.EqualFold(unsigned, "nan") {
		// strconv refuses a sign on "nan"; Python keeps it.
		if strings.HasPrefix(t, "-") {
			return math.Copysign(math.NaN(), -1), nil
		}
		return math.NaN(), nil
	}
	v, err := strconv.ParseFloat(t, 64)
	if errors.Is(err, strconv.ErrRange) {
		return v, nil // ±inf, as Python's float() gives
	}
	return v, err
}

// digitValue is the value of a Unicode decimal digit. Unicode puts each
// script's digits 0 to 9 in a run of ten, so it is the distance from the
// run's zero.
func digitValue(r rune) int {
	for _, rg := range unicode.Nd.R16 {
		if r >= rune(rg.Lo) && r <= rune(rg.Hi) {
			return int(r-rune(rg.Lo)) % 10
		}
	}
	for _, rg := range unicode.Nd.R32 {
		if r >= rune(rg.Lo) && r <= rune(rg.Hi) {
			return int(r-rune(rg.Lo)) % 10
		}
	}
	return 0
}

// dropUnderscores removes the "_" of "1_000", and refuses a "_" that is not
// between two digits, as Python's float() does.
func dropUnderscores(s string) (string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == '_' && (i == 0 || i == len(s)-1 || !isDigit(s[i-1]) || !isDigit(s[i+1])) {
			return "", false
		}
	}
	return strings.ReplaceAll(s, "_", ""), true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// Cut is Python's s[:n]: the first n code points of s.
func Cut(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}
