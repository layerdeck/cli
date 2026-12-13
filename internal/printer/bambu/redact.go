package bambu

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// The capture redaction of the Python bridge (layerdeck_ams.py 1.6.13:
// REDACT_KEYS, REDACT_HEX_KEYS, REDACTED and Redactor), so a capture
// `layerdeck ams --capture` writes reads like one Python wrote, and replays
// with `layerdeck ams --replay-loads`. The bambu-spike tool's report uses it
// too, with keys of its own (Redaction.Keep and Extra).

var redactKeys = map[string]string{
	"sn": "SN", "serial": "SN", "dev_id": "SN",
	"ip": "IP", "ip_address": "IP",
	"ssid": "SSID", "mac": "MAC", "user_id": "USER",
	"subtask_name": "NAME", "gcode_file": "NAME",
}

var redactHexKeys = map[string]bool{"tag_uid": true, "tray_uuid": true}

// Redacted is written into every redacted file as its "redacted" list,
// word for word as Python's REDACTED.
var Redacted = []string{
	`the printer serial, also inside longer strings, as "SERIAL"`,
	`the LAN access code, wherever it appears, as "ACCESS-CODE"`,
	`every dotted IPv4 address in any string, and the values of "ip" and "ip_address", as "IP-n"`,
	`the values of "sn", "serial" and "dev_id" (printer and AMS unit serials) as "SN-n"`,
	`the values of "ssid", "mac" and "user_id" as "SSID-n", "MAC-n", "USER-n"`,
	`the job names in "subtask_name" and "gcode_file" as "NAME-n"`,
	`every non-zero "tag_uid" and "tray_uuid" as a hex counter of the same length (all zeros, no tag, is kept)`,
}

type redactor struct {
	serial string
	codes  []string // the access codes, longest first
	ips    []string // the configured addresses, longest first
	keep   map[string]bool
	extra  map[string]string // more keys to redact, by kind (Redaction.Extra)
	seen   map[[2]string]string
	counts map[string]int
}

func newRedactor(serial string, ips []string, accessCode string, keep ...string) *redactor {
	r := &redactor{
		serial: serial,
		keep:   map[string]bool{}, seen: map[[2]string]string{}, counts: map[string]int{},
	}
	r.addCodes(accessCode)
	for _, k := range keep {
		r.keep[k] = true
	}
	for _, ip := range ips {
		if ip != "" {
			r.placeholder("IP", ip)
			r.ips = append(r.ips, ip)
		}
	}
	// A longer address first, so 10.0.0.10 is not cut short by 10.0.0.1.
	sort.SliceStable(r.ips, func(i, j int) bool { return len(r.ips[i]) > len(r.ips[j]) })
	return r
}

// addCodes adds access codes to replace: each distinct non-empty one, the
// longest first, so one that holds another is replaced whole.
func (r *redactor) addCodes(codes ...string) {
	for _, c := range codes {
		if c != "" && !slices.Contains(r.codes, c) {
			r.codes = append(r.codes, c)
		}
	}
	sort.SliceStable(r.codes, func(i, j int) bool { return len(r.codes[i]) > len(r.codes[j]) })
}

// placeholder gives the same value the same placeholder throughout one
// document, so it still shows which trays share a spool.
func (r *redactor) placeholder(kind, value string) string {
	key := [2]string{kind, value}
	if p, ok := r.seen[key]; ok {
		return p
	}
	r.counts[kind]++
	n := r.counts[kind]
	p := fmt.Sprintf("%s-%d", kind, n)
	if strings.HasPrefix(kind, "HEX") {
		p = value
		if value != "" {
			s := fmt.Sprintf("%0*X", len(value), n)
			p = s[len(s)-len(value):]
		}
	}
	r.seen[key] = p
	return p
}

func (r *redactor) text(s string) string {
	for _, code := range r.codes {
		s = strings.ReplaceAll(s, code, "ACCESS-CODE")
	}
	if r.serial != "" {
		s = replaceFold(s, r.serial, "SERIAL")
	}
	// This one rule is stricter than Python. Python's IPv4 pattern ends in
	// (?![\d.]), so an address followed by a full stop ("connect to
	// 10.0.0.9.") passes through. The spike writes error strings into files
	// meant to be shared, and those end in a full stop, so the configured
	// addresses are also replaced literally, at an address boundary only (see
	// replaceAtBoundary). Any other address keeps Python's gap.
	for _, ip := range r.ips {
		s = replaceAtBoundary(s, ip, r.placeholder("IP", ip))
	}
	return replaceIPv4(s, func(ip string) string { return r.placeholder("IP", ip) })
}

// replaceFold replaces sub in s whatever the case: a serial typed in
// lowercase must still match the uppercase one in a certificate or a reply.
// It compares windows of equal length, which is exact for a serial's ASCII.
func replaceFold(s, sub, repl string) string {
	n := len(sub)
	if n == 0 {
		return s
	}
	var b strings.Builder
	copied := 0
	for i := 0; i+n <= len(s); {
		if strings.EqualFold(s[i:i+n], sub) {
			b.WriteString(s[copied:i])
			b.WriteString(repl)
			i += n
			copied = i
			continue
		}
		i++
	}
	b.WriteString(s[copied:])
	return b.String()
}

// replaceAtBoundary replaces ip with repl where it is a whole address: no
// digit before it, and after it neither a digit nor a dot followed by a digit.
// A dot followed by anything else, or by the end, still matches, which is the
// sentence case ("connect to 10.0.0.9."). A match that fails the boundary is
// left for replaceIPv4, which redacts 10.0.0.91 or 110.0.0.9 whole, as Python
// does, instead of leaving a digit of a neighbouring address behind.
func replaceAtBoundary(s, ip, repl string) string {
	var b strings.Builder
	copied := 0 // s[:copied] is already in b
	for search := 0; search < len(s); {
		i := strings.Index(s[search:], ip)
		if i < 0 {
			break
		}
		i += search
		end := i + len(ip)
		before := i == 0 || !isDigit(s[i-1])
		after := end == len(s) || (!isDigit(s[end]) && (s[end] != '.' || end+1 == len(s) || !isDigit(s[end+1])))
		if !before || !after {
			search = i + 1
			continue
		}
		b.WriteString(s[copied:i])
		b.WriteString(repl)
		copied, search = end, end
	}
	b.WriteString(s[copied:])
	return b.String()
}

func (r *redactor) str(key, s string) string {
	switch kind, named := redactKeys[key]; {
	case redactHexKeys[key]:
		if strings.Trim(s, "0 ") == "" {
			return s // no tag
		}
		return r.placeholder("HEX-"+key, strings.TrimSpace(s))
	case named:
		if strings.TrimSpace(s) == "" {
			return s
		}
		return r.placeholder(kind, s)
	case r.extra[key] != "":
		if v := strings.TrimSpace(s); v == "" || v == "0" {
			return s
		}
		return r.placeholder(r.extra[key], s)
	case r.keep[key]:
		return s
	}
	return r.text(s)
}

// replaceIPv4 replaces every dotted IPv4 address the way Python's
// (?<![\d.])(?:\d{1,3}\.){3}\d{1,3}(?![\d.]) finds them: four runs of one
// to three digits joined by dots, with no digit or dot on either side. RE2
// has no lookaround, so it is matched by hand.
func replaceIPv4(s string, repl func(string) string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); {
		if !isDigit(s[i]) || (i > 0 && (isDigit(s[i-1]) || s[i-1] == '.')) {
			i++
			continue
		}
		end, ok := matchIPv4(s, i)
		if !ok {
			i++
			continue
		}
		b.WriteString(s[last:i])
		b.WriteString(repl(s[i:end]))
		last, i = end, end
	}
	b.WriteString(s[last:])
	return b.String()
}

func matchIPv4(s string, i int) (int, bool) {
	for group := range 4 {
		start := i
		for i < len(s) && isDigit(s[i]) && i-start < 3 {
			i++
		}
		if i == start || (i < len(s) && isDigit(s[i])) {
			return 0, false
		}
		if group < 3 {
			if i >= len(s) || s[i] != '.' {
				return 0, false
			}
			i++
		}
	}
	if i < len(s) && s[i] == '.' {
		return 0, false
	}
	return i, true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// redactJSON walks doc in document order, as Python walks a dict, so the
// placeholders are numbered as Python numbers them. Numbers keep their
// spelling. The output is compact JSON.
func (r *redactor) redactJSON(doc []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var out bytes.Buffer
	if err := r.value(dec, &out, "", 0); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("redact: data after the document")
	}
	return out.Bytes(), nil
}

// value copies one value. key is the key it sits under; an array passes its
// own key to its elements, as Python's Redactor does.
func (r *redactor) value(dec *json.Decoder, out *bytes.Buffer, key string, depth int) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		closing := byte('}')
		if t == '[' {
			closing = ']'
		}
		out.WriteByte(byte(t))
		wrote := 0
		for dec.More() {
			child := key
			if t == '{' {
				k, err := dec.Token()
				if err != nil {
					return err
				}
				child, _ = k.(string)
				if depth == 0 && child == "redacted" {
					// Python's out["redacted"] = ... replaces an existing
					// member. Walk it into a scratch buffer so the numbering
					// of later placeholders stays Python's, then drop it.
					if err := r.value(dec, &bytes.Buffer{}, child, depth+1); err != nil {
						return err
					}
					continue
				}
				if wrote > 0 {
					out.WriteByte(',')
				}
				writeString(out, child)
				out.WriteByte(':')
			} else if wrote > 0 {
				out.WriteByte(',')
			}
			wrote++
			if err := r.value(dec, out, child, depth+1); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return err
		}
		out.WriteByte(closing)
	case string:
		writeString(out, r.str(key, t))
	case json.Number:
		// Python redacts an int under a named key, never a float.
		kind, named := redactKeys[key]
		n, isInt := new(big.Int).SetString(string(t), 10)
		extra := r.extra[key]
		switch {
		case named && isInt:
			writeString(out, r.placeholder(kind, n.String()))
		case extra != "" && isInt && n.Sign() != 0:
			writeString(out, r.placeholder(extra, n.String()))
		default:
			out.WriteString(string(t))
		}
	case bool:
		out.WriteString(strconv.FormatBool(t))
	case nil:
		out.WriteString("null")
	}
	return nil
}

func writeString(out *bytes.Buffer, s string) {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	out.Truncate(out.Len() - 1) // Encode's newline
}

// Redaction is what to replace in a JSON document: the printer's serial,
// its addresses and its access code, wherever they appear, and the values
// of Python's REDACT_KEYS and REDACT_HEX_KEYS. Values under Keep are left
// as they are; Extra names more keys to redact, by placeholder kind ("0"
// and "" are kept). Notes is the "redacted" list written into the result:
// Redacted when nil. AccessCodes are more access codes to replace as
// AccessCode is: every code the printer may have been given.
type Redaction struct {
	Serial      string
	IPs         []string
	AccessCode  string
	AccessCodes []string
	Keep        []string
	Extra       map[string]string
	Notes       []string
}

// Apply redacts a JSON object and sets its "redacted" list, as Python's
// redact() does. The same value gets the same placeholder throughout.
func (x Redaction) Apply(doc []byte) ([]byte, error) {
	r := newRedactor(x.Serial, x.IPs, x.AccessCode, x.Keep...)
	r.addCodes(x.AccessCodes...)
	r.extra = x.Extra
	notes := x.Notes
	if notes == nil {
		notes = Redacted
	}
	return redactWith(r, doc, notes)
}

// redactDocument is a capture's redaction (Python's redact()), keeping the
// values under keep.
func redactDocument(doc []byte, serial string, ips []string, accessCode string, keep ...string) ([]byte, error) {
	return Redaction{Serial: serial, IPs: ips, AccessCode: accessCode, Keep: keep}.Apply(doc)
}

func redactWith(r *redactor, doc []byte, notes []string) ([]byte, error) {
	out, err := r.redactJSON(doc)
	if err != nil {
		return nil, err
	}
	if len(out) < 2 || out[0] != '{' {
		return nil, errors.New("redact: the document is not a JSON object")
	}
	list, err := json.Marshal(notes)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.Write(out[:len(out)-1])
	if len(out) > 2 {
		b.WriteByte(',')
	}
	b.WriteString(`"redacted":`)
	b.Write(list)
	b.WriteByte('}')
	return b.Bytes(), nil
}
