package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

const configUsage = `usage: layerdeck config get [KEY]
       layerdeck config set KEY VALUE

Reads or changes one setting in config.v2.json. get with no key lists them
all. A running daemon applies a change at once. A secret is never given on
the command line, where the shell's history would keep it: token and
printers.SERIAL.access_code show only as "set" or "not set". Set the token
with layerdeck link, or put it in a file and set token_file
(access_code_file for a printer). A read-only config (Nix, an
administrator) is not changed: set prints the line to put in it.

  server                     the API server, https (http only to this
                             machine). A new one drops the old one's token,
                             pending link and saved items
  site                       the website, for updates (link saves it)
  auto_update                true or false: the daemon updates itself
  update_channel             stable or pre-release
  ams_preview                true or false: send each job's plate image
  crash_reports              true (default) or false: send a report when a
                             part of the client crashes. On unless set to
                             false. It holds this
                             version, the system, which part crashed, the Go
                             error text for a runtime error, and function
                             names with line numbers. Never a token, an
                             access code, a path, a serial or file contents
  remote_update              true (default) or false: the website can start
                             an update of this computer. It installs the
                             newest signed release of the channel, as
                             layerdeck update does
  token_file                 a file whose first line is the token
  token                      get only: set or not set
  printers.SERIAL.ip         the printer's address
  printers.SERIAL.name       its name
  printers.SERIAL.ams_model  its AMS model
  printers.SERIAL.access_code_file   a file holding its access code
  printers.SERIAL.ca_file    a CA file that signs its certificate
  printers.SERIAL.access_code        get only: set or not set
  printers.SERIAL.cert_sha256, printers.SERIAL.ftps_cert_sha256,
  printers.SERIAL.printer_id get only

An empty VALUE ("") removes a key that has a default (site,
update_channel, auto_update, ams_preview, crash_reports, remote_update,
token_file and the printer fields).
`

// errSecret is a secret given on the command line.
type errSecret struct{ key, how string }

func (e errSecret) Error() string {
	return fmt.Sprintf("%s is a secret and is never given on the command line, where the shell's history would keep it. %s", e.key, style.Capital(e.how))
}

var errGetOnly = errors.New("can be read here but not set")

// setting is one key: how to show it and how to change it.
type setting struct {
	get func(c config.Config) string
	set func(c *config.Config, v string) error // nil: get only
}

// flagSetting is a true or false key; unset is def.
func flagSetting(field func(c *config.Config) **bool, def bool) setting {
	return setting{
		get: func(c config.Config) string {
			if p := *field(&c); p != nil {
				return fmt.Sprint(*p)
			}
			return fmt.Sprint(def)
		},
		set: func(c *config.Config, v string) error {
			switch v {
			case "":
				*field(c) = nil
			case "true", "false":
				b := v == "true"
				*field(c) = &b
			default:
				return fmt.Errorf("must be true or false, not %q", v)
			}
			return nil
		},
	}
}

// settings is every top-level key.
var settings = map[string]setting{
	"server": {get: func(c config.Config) string { return api.Shown(c.ServerOrDefault()) }},
	"site": {
		get: func(c config.Config) string {
			site, err := update.Site(c)
			if err != nil {
				return "(not known)"
			}
			return site
		},
		set: func(c *config.Config, v string) error {
			if v == "" {
				c.Site = ""
				return nil
			}
			s, err := api.ParseServer(v)
			if err != nil {
				return err
			}
			c.Site = s.String()
			return nil
		},
	},
	"auto_update": flagSetting(func(c *config.Config) **bool { return &c.AutoUpdate }, false),
	"update_channel": {
		get: func(c config.Config) string { return update.ChannelOf(c, version.Version) },
		set: func(c *config.Config, v string) error {
			if v != "" {
				if err := update.CheckChannel(v); err != nil {
					return err
				}
			}
			c.UpdateChannel = v
			return nil
		},
	},
	"ams_preview":   flagSetting(func(c *config.Config) **bool { return &c.AMSPreview }, true),
	"crash_reports": flagSetting(func(c *config.Config) **bool { return &c.CrashReports }, true),
	"remote_update": flagSetting(func(c *config.Config) **bool { return &c.RemoteUpdate }, true),
	"token_file": {
		get: func(c config.Config) string { return c.TokenFile },
		set: func(c *config.Config, v string) error { c.TokenFile = v; return nil },
	},
	"token": {get: func(c config.Config) string {
		token, err := c.TokenValue()
		if err != nil {
			return fmt.Sprintf("cannot be read (%v)", err)
		}
		return string(control.PresenceOf(token))
	}},
}

// printerFields are the keys under printers.SERIAL.
var printerFields = []string{"ip", "name", "ams_model", "access_code_file", "ca_file", "access_code", "cert_sha256", "ftps_cert_sha256", "printer_id"}

func printerField(p *config.Printer, field string) *string {
	switch field {
	case "ip":
		return &p.IP
	case "name":
		return &p.Name
	case "ams_model":
		return &p.AMSModel
	case "access_code_file":
		return &p.AccessCodeFile
	case "ca_file":
		return &p.CAFile
	case "cert_sha256":
		return &p.CertSHA256
	case "ftps_cert_sha256":
		return &p.FTPSCertSHA256
	case "printer_id":
		return &p.PrinterID
	}
	return nil
}

// printerKey splits printers.SERIAL.FIELD.
func printerKey(key string) (serial, field string, ok bool) {
	rest, ok := strings.CutPrefix(key, "printers.")
	if !ok {
		return "", "", false
	}
	i := strings.LastIndex(rest, ".")
	if i <= 0 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], slices.Contains(printerFields, rest[i+1:])
}

func findPrinter(c *config.Config, serial string) (*config.Printer, error) {
	for i := range c.Printers {
		if strings.EqualFold(c.Printers[i].Serial, serial) {
			return &c.Printers[i], nil
		}
	}
	return nil, fmt.Errorf("the config has no printer %s. See the printers with: %s", serial, hint.Command("config", "get"))
}

// getKey is one key's value as config get shows it.
func getKey(c config.Config, key string) (string, error) {
	if serial, field, ok := printerKey(key); ok {
		p, err := findPrinter(&c, serial)
		if err != nil {
			return "", err
		}
		if field == "access_code" {
			code, err := p.AccessCodeValue()
			if err != nil {
				return fmt.Sprintf("cannot be read (%v)", err), nil
			}
			return string(control.PresenceOf(code)), nil
		}
		return *printerField(p, field), nil
	}
	s, ok := settings[key]
	if !ok {
		return "", unknownKey(key)
	}
	return s.get(c), nil
}

func unknownKey(key string) error {
	return fmt.Errorf("there is no setting %q. See them all with: %s", key, hint.Command("config", "--help"))
}

// setKey changes key to value in c.
func setKey(c *config.Config, key, value string) error {
	if serial, field, ok := printerKey(key); ok {
		switch field {
		case "access_code":
			return errSecret{key, "put it in a file and set: " + hint.Command("config", "set", "printers."+serial+".access_code_file", "PATH")}
		case "cert_sha256", "ftps_cert_sha256", "printer_id":
			return fmt.Errorf("%s %w: a certificate is trusted with layerdeck ams --trust-new-cert, and the printer id comes from your account", key, errGetOnly)
		case "ip":
			if strings.ContainsAny(value, " /\\@") {
				return fmt.Errorf("%q is not a printer address. Give its IP address or host name", value)
			}
		}
		p, err := findPrinter(c, serial)
		if err != nil {
			return err
		}
		*printerField(p, field) = value
		return nil
	}
	if key == "token" {
		return errSecret{key, "link this computer with: " + hint.Command("link") + ", or put the token in a file and set: " + hint.Command("config", "set", "token_file", "PATH")}
	}
	s, ok := settings[key]
	if !ok {
		return unknownKey(key)
	}
	if s.set == nil {
		return fmt.Errorf("%s %w", key, errGetOnly)
	}
	return s.set(c, value)
}

// listKeys is every key with its value, the printers' after the rest.
func listKeys(c config.Config, w io.Writer) {
	for _, key := range []string{"server", "site", "auto_update", "update_channel", "ams_preview", "crash_reports", "remote_update", "token", "token_file"} {
		v, _ := getKey(c, key)
		fmt.Fprintf(w, "%s = %s\n", key, v)
	}
	for _, p := range c.Printers {
		for _, field := range printerFields {
			key := "printers." + p.Serial + "." + field
			if v, _ := getKey(c, key); v != "" {
				fmt.Fprintf(w, "%s = %s\n", key, v)
			}
		}
	}
}

// runConfig is layerdeck config get|set.
func runConfig(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, configUsage)
		return 2
	}
	if args[0] == "-h" || args[0] == "--help" || slices.Contains(args[1:], "--help") {
		fmt.Fprint(stdout, configUsage)
		return 0
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	switch {
	case args[0] == "get" && len(args) <= 2:
		cfg, err := config.LoadReadOnly()
		if err != nil {
			lines(stderr).Error("layerdeck config: ", err.Error(), out.Fix{})
			return 1
		}
		if len(args) == 1 {
			listKeys(cfg, stdout)
			return 0
		}
		v, err := getKey(cfg, args[1])
		if err != nil {
			lines(stderr).Error("layerdeck config get: ", err.Error(), out.Fix{})
			return 1
		}
		fmt.Fprintln(stdout, v)
		return 0
	case args[0] == "set" && len(args) == 3:
		return configSet(args[1], args[2], stdout, stderr)
	}
	usageError(stderr, "layerdeck config: ", fmt.Sprintf("%q is not a config command", strings.Join(args, " ")), configUsage)
	return 2
}

func configSet(key, value string, stdout, stderr io.Writer) int {
	o, e := lines(stdout), lines(stderr)
	if key == "server" {
		if _, err := api.ParseServer(value); err != nil {
			e.Error("layerdeck config set server: ", err.Error()+". Nothing was changed", out.Fix{})
			return 1
		}
		cfg, err := printhook.SwitchServer(value)
		if err != nil {
			e.Error("layerdeck config set: ", err.Error(), out.Fix{})
			return 1
		}
		line := "server = " + api.Shown(cfg.ServerOrDefault())
		o.Line(style.Good, "Set "+line, line)
		tellDaemonReload()
		return 0
	}
	// Refused before the config is opened: a secret or a bad value never
	// waits on the lock or meets a read-only config.
	var probe config.Config
	if serial, _, ok := printerKey(key); ok {
		probe.Printers = []config.Printer{{Serial: serial}}
	}
	if err := setKey(&probe, key, value); err != nil {
		e.Error("layerdeck config set "+key+": ", err.Error(), out.Fix{})
		return 1
	}
	var shown string
	err := config.Update(func(c *config.Config) (bool, error) {
		if err := setKey(c, key, value); err != nil {
			return false, err
		}
		shown, _ = getKey(*c, key)
		return true, nil
	})
	var ro *config.ReadOnlyError
	switch {
	case errors.As(err, &ro):
		e.Error("layerdeck config set: ", ro.Error(), out.Fix{Text: style.Capital(lineToAdd(key, value))})
		return 1
	case err != nil:
		e.Error("layerdeck config set "+key+": ", err.Error(), out.Fix{})
		return 1
	}
	o.Line(style.Good, "Set "+key+" = "+shown, key+" = "+shown)
	tellDaemonReload()
	return 0
}

// lineToAdd says what to put in a config that cannot be written.
func lineToAdd(key, value string) string {
	var v any = value
	if value == "true" || value == "false" {
		v = value == "true"
	}
	if serial, field, ok := printerKey(key); ok {
		return fmt.Sprintf("put this line in the entry of %q under \"printers\": %s", serial, config.Line(field, v))
	}
	if value == "" {
		return fmt.Sprintf("remove the key %q from it", key)
	}
	return "put this line in it: " + config.Line(key, v)
}

// tellDaemonReload asks a running daemon to read the config now.
func tellDaemonReload() {
	_ = control.Reload(context.Background(), netx.Dial(), control.Path(), control.PokeTimeout)
}
