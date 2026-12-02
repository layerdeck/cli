package config

import (
	"encoding/json"
	"reflect"
	"strings"
)

// knownKeys are the JSON names of a struct's fields.
func knownKeys(t reflect.Type) map[string]bool {
	keys := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			keys[name] = true
		}
	}
	return keys
}

// withExtra adds the keys this binary does not know back to its own JSON.
// A key the struct knows (keys) is never taken from extra, whatever put it
// there: its own field is the one that is written, and a value of another
// type would make the file unreadable.
func withExtra(known []byte, extra map[string]json.RawMessage, keys map[string]bool) ([]byte, error) {
	if len(extra) == 0 {
		return known, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(known, &m); err != nil {
		return nil, err
	}
	for k, v := range extra {
		if keys[k] {
			continue
		}
		if _, ok := m[k]; !ok {
			m[k] = v
		}
	}
	return json.Marshal(m)
}

// splitExtra is every key of data that is not a known one, as it was.
func splitExtra(data []byte, keys map[string]bool) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	for k := range m {
		if keys[k] {
			delete(m, k)
		}
	}
	if len(m) == 0 {
		return nil, nil
	}
	return m, nil
}

func (c Config) MarshalJSON() ([]byte, error) {
	type plain Config
	known, err := json.Marshal(plain(c))
	if err != nil {
		return nil, err
	}
	return withExtra(known, c.Extra, knownKeys(reflect.TypeFor[plain]()))
}

func (c *Config) UnmarshalJSON(data []byte) error {
	type plain Config
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	extra, err := splitExtra(data, knownKeys(reflect.TypeOf(p)))
	if err != nil {
		return err
	}
	p.Extra = extra
	*c = Config(p)
	return nil
}

func (p Printer) MarshalJSON() ([]byte, error) {
	type plain Printer
	known, err := json.Marshal(plain(p))
	if err != nil {
		return nil, err
	}
	return withExtra(known, p.Extra, knownKeys(reflect.TypeFor[plain]()))
}

func (p *Printer) UnmarshalJSON(data []byte) error {
	type plain Printer
	var q plain
	if err := json.Unmarshal(data, &q); err != nil {
		return err
	}
	extra, err := splitExtra(data, knownKeys(reflect.TypeOf(q)))
	if err != nil {
		return err
	}
	q.Extra = extra
	*p = Printer(q)
	return nil
}
