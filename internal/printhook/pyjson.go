package printhook

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Encode is the body as Python's encode_body writes it:
// json.dumps(body, separators=(",", ":")). The bytes matter, not only the
// values: FitBody measures them against MaxBodyBytes, and they are what the
// outbox keeps and the API receives. Python writes a float as repr does
// (1.0, 1e-05, 1e+16), escapes every character outside printable ASCII
// (ensure_ascii), and leaves <, > and & alone; encoding/json does none of
// that.
func Encode(v any) []byte {
	var buf bytes.Buffer
	pyEncode(&buf, reflect.ValueOf(v), "", "")
	return buf.Bytes()
}

// EncodeIndent is json.dumps(body, indent=2), as --dry-run prints it.
func EncodeIndent(v any) []byte {
	var buf bytes.Buffer
	pyEncode(&buf, reflect.ValueOf(v), "  ", "\n")
	return buf.Bytes()
}

// pyEncode writes v. indent is "" for the compact form; prefix is the
// newline and indentation of the current level when indenting.
func pyEncode(buf *bytes.Buffer, v reflect.Value, indent, prefix string) {
	if !v.IsValid() {
		buf.WriteString("null")
		return
	}
	if raw, ok := v.Interface().(json.RawMessage); ok {
		buf.Write(raw)
		return
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			buf.WriteString("null")
			return
		}
		pyEncode(buf, v.Elem(), indent, prefix)
	case reflect.Struct:
		var keys []string
		var values []reflect.Value
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			name, omitEmpty, ok := jsonField(t.Field(i))
			if !ok || (omitEmpty && v.Field(i).IsZero()) {
				continue
			}
			keys = append(keys, name)
			values = append(values, v.Field(i))
		}
		writeObject(buf, keys, values, indent, prefix)
	case reflect.Map:
		if v.IsNil() {
			buf.WriteString("null")
			return
		}
		// A Go map has no order; a dict keeps the order it was filled in.
		// The payload has no maps, so sorted keys are only a stable choice.
		keys := make([]string, 0, v.Len())
		byKey := map[string]reflect.Value{}
		for _, k := range v.MapKeys() {
			keys = append(keys, k.String())
			byKey[k.String()] = v.MapIndex(k)
		}
		sort.Strings(keys)
		values := make([]reflect.Value, len(keys))
		for i, k := range keys {
			values[i] = byKey[k]
		}
		writeObject(buf, keys, values, indent, prefix)
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			buf.WriteString("null")
			return
		}
		if v.Len() == 0 {
			buf.WriteString("[]")
			return
		}
		inner := prefix + indent
		buf.WriteByte('[')
		for i := 0; i < v.Len(); i++ {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.WriteString(inner)
			pyEncode(buf, v.Index(i), indent, inner)
		}
		buf.WriteString(prefix)
		buf.WriteByte(']')
	case reflect.String:
		writeString(buf, v.String())
	case reflect.Bool:
		buf.WriteString(strconv.FormatBool(v.Bool()))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		buf.WriteString(strconv.FormatInt(v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		buf.WriteString(strconv.FormatUint(v.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		buf.WriteString(pyFloat(v.Float()))
	default:
		buf.WriteString("null") // channels and functions are never in a body
	}
}

// jsonField is the key encoding/json would use for a struct field.
func jsonField(f reflect.StructField) (name string, omitEmpty, ok bool) {
	if !f.IsExported() {
		return "", false, false
	}
	tag := f.Tag.Get("json")
	if tag == "-" {
		return "", false, false
	}
	name, opts, _ := strings.Cut(tag, ",")
	if name == "" {
		name = f.Name
	}
	return name, strings.Contains(","+opts+",", ",omitempty,"), true
}

func writeObject(buf *bytes.Buffer, keys []string, values []reflect.Value, indent, prefix string) {
	if len(keys) == 0 {
		buf.WriteString("{}")
		return
	}
	inner := prefix + indent
	sep := ":"
	if indent != "" {
		sep = ": "
	}
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(inner)
		writeString(buf, k)
		buf.WriteString(sep)
		pyEncode(buf, values[i], indent, inner)
	}
	buf.WriteString(prefix)
	buf.WriteByte('}')
}

// pyFloat is float.__repr__, which json.dumps uses: the shortest digits
// that read back as the same double, in positional form from 1e-4 up to
// below 1e16 (with ".0" when whole) and in exponent form outside it.
func pyFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	sci := strconv.FormatFloat(f, 'e', -1, 64) // "1e+16", "1.5e-05": Python's exponent form
	exp, err := strconv.Atoi(sci[strings.IndexByte(sci, 'e')+1:])
	if err != nil || exp < -4 || exp >= 16 {
		return sci
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

const hexDigits = "0123456789abcdef"

// writeString is json.dumps's ensure_ascii string: printable ASCII as it
// is, \" \\ \b \f \n \r \t by name, everything else as \uXXXX (a
// surrogate pair above U+FFFF). A byte that is not UTF-8 is U+FFFD, as
// Python's decode with "replace" would have made it.
func writeString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			switch {
			case r >= 0x20 && r <= 0x7e:
				buf.WriteRune(r)
			case r > 0xffff:
				r -= 0x10000
				writeU(buf, 0xd800+(r>>10))
				writeU(buf, 0xdc00+(r&0x3ff))
			default:
				if r == utf8.RuneError {
					r = 0xfffd
				}
				writeU(buf, r)
			}
		}
	}
	buf.WriteByte('"')
}

func writeU(buf *bytes.Buffer, r rune) {
	buf.WriteString(`\u`)
	for shift := 12; shift >= 0; shift -= 4 {
		buf.WriteByte(hexDigits[(r>>uint(shift))&0xf])
	}
}
