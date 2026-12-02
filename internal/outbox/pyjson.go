package outbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// Python's json module writes NaN, Infinity and -Infinity for a float that
// is not finite, and reads them back; Python 1.6.12 can put one in a print
// (estimated_g:NaN). encoding/json refuses them. So an item's body is never
// decoded or re-encoded: decodeItem finds it by its place in the file and
// keeps its bytes, encodeItem splices them back, and the client sends them
// as they are.

var errNotJSON = errors.New("not JSON as Python's json module reads it")

// pyNumber is a JSON number, the only number form besides Python's three
// words.
var pyNumber = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?`)

type pyScanner struct {
	b []byte
	i int
}

func (s *pyScanner) space() {
	for s.i < len(s.b) && (s.b[s.i] == ' ' || s.b[s.i] == '\t' || s.b[s.i] == '\n' || s.b[s.i] == '\r') {
		s.i++
	}
}

func (s *pyScanner) word(w string) bool {
	if bytes.HasPrefix(s.b[s.i:], []byte(w)) {
		s.i += len(w)
		return true
	}
	return false
}

// value reads one value. In an object, key is called with each member's
// key and the span of its value.
func (s *pyScanner) value(member func(key string, start, end int)) error {
	s.space()
	if s.i >= len(s.b) {
		return errNotJSON
	}
	switch s.b[s.i] {
	case '{':
		return s.object(member)
	case '[':
		s.i++
		s.space()
		if s.word("]") {
			return nil
		}
		for {
			if err := s.value(nil); err != nil {
				return err
			}
			s.space()
			if s.word("]") {
				return nil
			}
			if !s.word(",") {
				return errNotJSON
			}
		}
	case '"':
		_, err := s.str()
		return err
	}
	for _, w := range []string{"true", "false", "null", "NaN", "Infinity", "-Infinity"} {
		if s.word(w) {
			return nil
		}
	}
	if n := pyNumber.Find(s.b[s.i:]); len(n) > 0 {
		s.i += len(n)
		return nil
	}
	return errNotJSON
}

func (s *pyScanner) object(member func(key string, start, end int)) error {
	s.i++ // {
	s.space()
	if s.word("}") {
		return nil
	}
	for {
		s.space()
		key, err := s.str()
		if err != nil {
			return err
		}
		s.space()
		if !s.word(":") {
			return errNotJSON
		}
		s.space()
		start := s.i
		if err := s.value(nil); err != nil {
			return err
		}
		if member != nil {
			member(key, start, s.i)
		}
		s.space()
		if s.word("}") {
			return nil
		}
		if !s.word(",") {
			return errNotJSON
		}
	}
}

// str reads a string and returns it decoded.
func (s *pyScanner) str() (string, error) {
	if s.i >= len(s.b) || s.b[s.i] != '"' {
		return "", errNotJSON
	}
	start := s.i
	for s.i++; s.i < len(s.b); s.i++ {
		switch c := s.b[s.i]; {
		case c == '\\':
			s.i++
		case c < 0x20:
			return "", errNotJSON
		case c == '"':
			s.i++
			var out string
			if err := json.Unmarshal(s.b[start:s.i], &out); err != nil {
				return "", errNotJSON
			}
			return out, nil
		}
	}
	return "", errNotJSON
}

// pyValid reports whether b is one JSON value as Python's json.loads reads
// it: JSON, plus NaN, Infinity and -Infinity.
func pyValid(b []byte) bool {
	s := pyScanner{b: b}
	if s.value(nil) != nil {
		return false
	}
	s.space()
	return s.i == len(b)
}

// decodeItem reads an outbox item as Python or this client wrote it. The
// body is kept byte for byte (json.RawMessage), NaN and all; the other
// fields are plain JSON.
func decodeItem(raw []byte, name string) (*Item, error) {
	s := pyScanner{b: raw}
	s.space()
	if s.i >= len(raw) || raw[s.i] != '{' {
		return nil, fmt.Errorf("%s is not an outbox item: %w", name, errNotJSON)
	}
	bodyStart, bodyEnd := -1, -1
	if err := s.object(func(key string, start, end int) {
		if key == "body" {
			bodyStart, bodyEnd = start, end
		}
	}); err != nil {
		return nil, fmt.Errorf("%s is not an outbox item: %w", name, err)
	}
	if s.space(); s.i != len(raw) {
		return nil, fmt.Errorf("%s is not an outbox item: %w", name, errNotJSON)
	}
	plain := raw
	if bodyStart >= 0 {
		plain = append(append(append([]byte{}, raw[:bodyStart]...), "null"...), raw[bodyEnd:]...)
	}
	var item Item
	if err := json.Unmarshal(plain, &item); err != nil {
		return nil, fmt.Errorf("%s is not an outbox item: %w", name, err)
	}
	if item.Format != Format {
		return nil, fmt.Errorf("%s is not an outbox item", name)
	}
	if bodyStart >= 0 {
		item.Body = append(json.RawMessage{}, raw[bodyStart:bodyEnd]...)
	}
	return &item, nil
}

// itemTail is what an item holds after its body.
type itemTail struct {
	LastAttemptAt string     `json:"last_attempt_at,omitempty"`
	Rejected      *Rejection `json:"rejected,omitempty"`
}

// encodeItem writes an item in Python's field order, with its body's bytes
// as they are. A body that Python's json module could not read is refused.
func encodeItem(item Item) ([]byte, error) {
	body := []byte(item.Body)
	if len(body) == 0 {
		body = []byte("null")
	}
	if !pyValid(body) {
		return nil, fmt.Errorf("the body of %s %s: %w", item.Kind, item.Label, errNotJSON)
	}
	head := item
	head.Body, head.LastAttemptAt, head.Rejected = nil, "", nil
	data, err := encode(head) // ends with "body":null}
	if err != nil {
		return nil, err
	}
	tail, err := encode(itemTail{item.LastAttemptAt, item.Rejected})
	if err != nil {
		return nil, err
	}
	const placeholder = `null}`
	if !bytes.HasSuffix(data, []byte(`"body":`+placeholder)) {
		return nil, errors.New("outbox: the body is not the last field written")
	}
	var out bytes.Buffer
	out.Write(data[:len(data)-len(placeholder)])
	out.Write(body)
	if len(tail) > 2 { // not {}
		out.WriteByte(',')
		out.Write(tail[1:])
	} else {
		out.WriteByte('}')
	}
	return out.Bytes(), nil
}
