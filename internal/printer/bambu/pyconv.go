package bambu

import (
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/layerdeck/cli/internal/pyfmt"
)

// The bridge reads loosely typed JSON the way Python 1.6.13 does, so a
// field the firmware sends as "3" or 3 means the same. These are its
// conversions, from decoded JSON (float64, string, bool, nil, map, slice).

// pyInt is Python's _int: int(value), or false. A float is cut toward zero,
// a string must be a whole number (surrounding spaces and a sign allowed),
// a bool is 1 or 0.
func pyInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		n, err := strconv.Atoi(pyfmt.Strip(x))
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// intPtr is pyInt as a pointer: nil when there is no number.
func intPtr(v any) *int {
	if n, ok := pyInt(v); ok {
		return &n
	}
	return nil
}

// hexInt is Python's _hex_int: a number as it is, else a hex string (an
// optional 0x prefix allowed, as int(s, 16) allows it).
func hexInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case bool:
		return pyInt(x)
	case string:
		s := pyfmt.Strip(x)
		s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
		n, err := strconv.ParseInt(s, 16, 64)
		if err != nil || s == "" {
			return 0, false
		}
		return int(n), true
	}
	return 0, false
}

// pyStr is Python's str(value or ""): "" for anything falsy, a whole float
// without its ".0" (JSON's integers), the rest as Python prints it.
func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return ""
	case float64:
		if x == 0 {
			return ""
		}
		if x == math.Trunc(x) && math.Abs(x) < 1e16 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	}
	return ""
}

// strip is str(value or "").strip().
func strip(v any) string { return pyfmt.Strip(pyStr(v)) }

// nonzero is Python's _nonzero: anything but zeros and spaces.
func nonzero(v any) bool { return strings.Trim(pyStr(v), "0 ") != "" }

// truthy is Python's bool(value) for decoded JSON.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// pyFloat is Python's float(value) for decoded JSON.
func pyFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		f, err := pyfmt.ParseFloat(x)
		return f, err == nil
	}
	return 0, false
}

// sameJSON is Python's == for two decoded JSON values.
func sameJSON(a, b any) bool { return reflect.DeepEqual(a, b) }

func itoa(n int) string { return strconv.Itoa(n) }
