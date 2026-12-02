package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"sort"

	"github.com/layerdeck/cli/internal/logx"
)

// importPython reads Python's config.json into a Config. from is "" when
// there is nothing to import. The Python file is only read.
func importPython() (c Config, from string, err error) {
	from = PythonPath()
	raw, err := os.ReadFile(from)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{Version: Version}, "", nil
	}
	if err != nil {
		return Config{Version: Version}, "", fmt.Errorf("cannot read %s to import it: %w", from, err)
	}
	var py map[string]json.RawMessage
	if err := json.Unmarshal(raw, &py); err != nil {
		logx.Warnf("%s is not valid JSON (%v); not importing it", from, err)
		return Config{Version: Version}, "", nil
	}
	c = Config{Version: Version, ImportedFrom: from}
	known := knownKeys(reflect.TypeFor[Config]())
	// take reads a key this importer maps. A value of the wrong type is
	// dropped, never kept as an extra key: written back, it would make
	// config.v2.json unreadable. The warning names the key, never the value.
	take := func(key string, into func(json.RawMessage) error) {
		v, ok := py[key]
		if !ok {
			return
		}
		delete(py, key)
		if err := into(v); err != nil {
			logx.Warnf("the key %q in %s has the wrong type; not importing it", key, from)
		}
	}
	str := func(dst *string) func(json.RawMessage) error {
		return func(v json.RawMessage) error {
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				return err
			}
			*dst = s
			return nil
		}
	}
	flag := func(dst **bool) func(json.RawMessage) error {
		return func(v json.RawMessage) error {
			var b *bool
			if err := json.Unmarshal(v, &b); err != nil {
				return err
			}
			*dst = b
			return nil
		}
	}
	take("server", str(&c.Server))
	take("site", str(&c.Site))
	take("token", str(&c.Token))
	take("pending_link", func(v json.RawMessage) error {
		var l *PendingLink
		if err := json.Unmarshal(v, &l); err != nil {
			return err
		}
		c.PendingLink = l
		return nil
	})
	take("auto_update", flag(&c.AutoUpdate))
	take("ams_preview", flag(&c.AMSPreview))
	var printers map[string]json.RawMessage
	take("ams_printers", func(v json.RawMessage) error { return json.Unmarshal(v, &printers) })
	serials := make([]string, 0, len(printers))
	for serial := range printers {
		serials = append(serials, serial)
	}
	sort.Strings(serials)
	for _, serial := range serials {
		var p Printer
		if err := json.Unmarshal(printers[serial], &p); err != nil {
			logx.Warnf("printer %s in %s is unreadable (%v); not imported", serial, from, err)
			continue
		}
		p.Serial = serial
		c.Printers = append(c.Printers, p)
	}
	for k, v := range py { // a key this binary does not know is kept as it was
		if known[k] { // a key of config.v2.json that Python never wrote with this meaning
			logx.Warnf("the key %q in %s is not a Python setting; not importing it", k, from)
			continue
		}
		if c.Extra == nil {
			c.Extra = map[string]json.RawMessage{}
		}
		c.Extra[k] = v
	}
	return c, from, nil
}
