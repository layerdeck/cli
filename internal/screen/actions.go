package screen

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/tui"
)

// prompt asks for one line of text: an address, an access code.
type prompt struct {
	label  string
	value  string
	secret bool
	done   func(m *Model, value string) tea.Cmd
}

func (p *prompt) view(s tui.Styles) string {
	shown := p.value
	if p.secret {
		shown = strings.Repeat("•", len([]rune(p.value)))
	}
	return s.Accent.Render(p.label+": ") + shown + "▏"
}

func (m Model) promptKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	p := m.prompt
	switch k.String() {
	case "esc", "ctrl+c":
		m.prompt = nil
		m.note = ""
		return m, nil
	case "enter":
		m.prompt = nil
		m.note = ""
		return m, p.done(&m, strings.TrimSpace(p.value))
	case "backspace":
		if r := []rune(p.value); len(r) > 0 {
			p.value = string(r[:len(r)-1])
		}
	case "ctrl+u":
		p.value = ""
	default:
		if t := k.Key().Text; t != "" && k.Key().Mod&^tea.ModShift == 0 {
			p.value += t
		}
	}
	return m, nil
}

// confirm asks yes or no before an action that cannot be taken back.
type confirm struct {
	question string
	yes      func(m *Model) tea.Cmd
}

// run runs a layerdeck command with the terminal handed over, and says
// how it ended.
func (m Model) run(words ...string) tea.Cmd {
	if m.d.Exec != nil {
		return m.d.Exec(words)
	}
	shown := m.d.Command(words...)
	return tea.Exec(&handover{argv: m.d.Argv(words...), shown: shown}, func(err error) tea.Msg {
		if err != nil {
			return noteMsg{level: style.Bad, text: fmt.Sprintf("%s ended with an error (%v). Its messages say what to fix.", shown, err)}
		}
		return noteMsg{level: style.Good, text: shown + " is done."}
	})
}

// handover runs a command in the terminal the screen hands over, then
// waits for Enter, so its messages can be read before the screen comes
// back.
type handover struct {
	argv          []string
	shown         string
	stdin         io.Reader
	stdout, error io.Writer
}

func (h *handover) SetStdin(r io.Reader)  { h.stdin = r }
func (h *handover) SetStdout(w io.Writer) { h.stdout = w }
func (h *handover) SetStderr(w io.Writer) { h.error = w }

func (h *handover) Run() error {
	if h.stdin == nil {
		h.stdin = os.Stdin
	}
	if h.stdout == nil {
		h.stdout = os.Stdout
	}
	if h.error == nil {
		h.error = os.Stderr
	}
	fmt.Fprintf(h.stdout, "\n$ %s\n\n", h.shown)
	cmd := exec.Command(h.argv[0], h.argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = h.stdin, h.stdout, h.error
	err := cmd.Run()
	fmt.Fprint(h.stdout, "\nPress Enter to go back to the status screen.")
	_, _ = bufio.NewReader(h.stdin).ReadString('\n')
	return err
}

// startDaemon starts the daemon the way this computer can: install the
// service, start it again, or say how to run it by hand.
func (m Model) startDaemon() tea.Cmd {
	svc := m.data.st.Service
	switch {
	case svc.Manager == "" || svc.Manager == service.None:
		return note(style.Warn, "No service manager here. Start the daemon in another terminal with: "+m.d.Command("run"))
	case svc.State == service.Missing:
		return m.run("service", "install")
	case svc.State == service.Managed:
		return note(style.Warn, "The service "+svc.Unit+" is managed outside Layerdeck ("+style.Home(svc.Path)+"). Start it there.")
	}
	return m.run("service", "restart")
}

// openHistory opens the website's print history, or shows its address
// when no browser can open here (over SSH).
func (m Model) openHistory() tea.Cmd {
	u := siteURL(m.data.cfg)
	switch {
	case u == "":
		return note(style.Warn, "The website of this server is not known yet. Link this computer again to learn it: "+m.d.Command("link"))
	case m.d.Open != nil && m.d.Open(u):
		return note(style.Good, "Opened "+u+" in the browser.")
	}
	return note(style.Info, "Open this address in a browser: "+u)
}

// save changes the config and asks the daemon to read it now. A config
// that must not be written gets lines, the lines a person puts in it by
// hand instead.
func (m Model) save(what, lines string, change func(c *config.Config) (bool, error)) tea.Cmd {
	d := m.d
	return func() tea.Msg {
		err := d.Update(change)
		var ro *config.ReadOnlyError
		switch {
		case errors.As(err, &ro):
			return noteMsg{level: style.Warn, text: fmt.Sprintf("Nothing was changed: %v. To %s, %s", err, what, lines)}
		case err != nil:
			return noteMsg{level: style.Bad, text: fmt.Sprintf("Could not %s: %v.", what, err)}
		}
		err = d.Reload(context.Background())
		switch {
		case errors.Is(err, control.ErrNoDaemon):
			return noteMsg{level: style.Good, text: "Saved. The daemon is not running, and uses this when it starts."}
		case err != nil:
			return noteMsg{level: style.Warn, text: fmt.Sprintf("Saved, but the daemon did not take the change (%v). It reads the config again within a few seconds.", err)}
		}
		return noteMsg{level: style.Good, text: "Saved. The daemon uses it now."}
	}
}

// inEntry is the advice for a line in a printer's entry.
func inEntry(serial, line string) string {
	return fmt.Sprintf("in the printers entry with %s, put: %s", config.Line("serial", serial), line)
}

// changePrinter is change for the config entry of serial.
func changePrinter(serial string, f func(p *config.Printer) bool) func(c *config.Config) (bool, error) {
	return func(c *config.Config) (bool, error) {
		for i := range c.Printers {
			if c.Printers[i].Serial == serial {
				return f(&c.Printers[i]), nil
			}
		}
		return false, fmt.Errorf("printer %s is no longer in the config", serial)
	}
}

// hostShape is an address a printer can have: an IP address or a host
// name, with nothing else in it.
var hostShape = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

func (m Model) printerKey(key string) (tea.Model, tea.Cmd) {
	p, ok := m.openPrinter()
	if !ok {
		return m, nil
	}
	if !p.inConfig && key != "d" {
		return m, note(style.Warn, "Printer "+p.serial+" is not in the config yet. The daemon adds it from your account within 5 minutes.")
	}
	serial := p.serial
	switch key {
	case "w":
		off := p.cfg.On()
		what, line := "turn its watcher off", inEntry(serial, config.Line("enabled", false))
		if !off {
			what, line = "turn its watcher on", "in the printers entry with "+config.Line("serial", serial)+`, remove "enabled": false`
		}
		return m, m.save(what, line, changePrinter(serial, func(c *config.Printer) bool {
			if off {
				f := false
				c.Enabled = &f
			} else {
				c.Enabled = nil
			}
			return true
		}))
	case "a":
		m.prompt = &prompt{label: "Address of " + p.name + " (IP address or host name)", value: p.cfg.IP,
			done: func(m *Model, v string) tea.Cmd {
				if v != "" && net.ParseIP(v) == nil && !hostShape.MatchString(v) {
					return note(style.Bad, fmt.Sprintf("%q is not an IP address or a host name. Nothing was changed.", v))
				}
				return m.save("change its address", inEntry(serial, config.Line("ip", v)), changePrinter(serial, func(c *config.Printer) bool {
					if c.IP == v {
						return false
					}
					c.IP = v
					return true
				}))
			}}
		return m, nil
	case "c":
		if p.cfg.AccessCodeFile != "" {
			return m, note(style.Warn, "The access code is read from "+config.SecretPath(p.cfg.AccessCodeFile)+". Change it in that file.")
		}
		m.prompt = &prompt{label: "Access code of " + p.name + " (on its screen)", secret: true,
			done: func(m *Model, v string) tea.Cmd {
				if v == "" || strings.ContainsAny(v, " \t") || len(v) > 64 {
					return note(style.Bad, "That is not an access code. Nothing was changed. It is on the printer's screen, under the network settings.")
				}
				// The advice never repeats the code: it names the key only.
				line := "in the printers entry with " + config.Line("serial", serial) + `, set "access_code" to the code on its screen`
				return m.save("change its access code", line, changePrinter(serial, func(c *config.Printer) bool {
					c.AccessCode = v
					return true
				}))
			}}
		return m, nil
	case "t":
		switch trustOf(p) {
		case trustChanged:
			return m, m.run("ams", "--serial", serial, "--repin")
		case trustFirst:
			return m, m.run("ams", "--serial", serial)
		default:
			if p.cfg.CertSHA256 == "" && p.cfg.CAFile == "" {
				return m, note(style.Info, "Set the printer's address and access code first, then trust its certificate.")
			}
			return m, note(style.Info, "The printer's certificate has not changed, so there is nothing to trust again.")
		}
	case "d":
		return m, m.run("doctor")
	}
	return m, nil
}

func (m Model) outboxKey(key string) (tea.Model, tea.Cmd) {
	d, running := m.d, m.data.st.Daemon == control.Running
	sendNow := func() tea.Msg {
		if running {
			if err := d.Poke(context.Background()); err == nil {
				return noteMsg{level: style.Good, text: "The daemon is sending the outbox now."}
			}
		}
		return noteMsg{level: style.Info, text: d.Flush(context.Background())}
	}
	switch key {
	case "f":
		if len(m.data.box) == 0 {
			return m, note(style.Info, "Nothing waits to be sent.")
		}
		return m, sendNow
	case "enter", "space":
		if len(m.data.box) == 0 {
			return m, nil
		}
		it := m.data.box[m.cursor[tabOutbox]]
		if !it.Refused {
			return m, sendNow
		}
		m.ask = &confirm{question: "The server refused " + it.What + ". Send it again? Do this only once its cause is fixed on the website. (y/n)",
			yes: func(m *Model) tea.Cmd {
				return func() tea.Msg {
					if err := d.Requeue(it.Name); err != nil {
						return noteMsg{level: style.Bad, text: fmt.Sprintf("Could not put it back: %v.", err)}
					}
					return sendNow()
				}
			}}
	case "x":
		refused := 0
		for _, it := range m.data.box {
			if it.Refused {
				refused++
			}
		}
		if refused == 0 {
			return m, note(style.Info, "No refused items to clear.")
		}
		m.ask = &confirm{question: fmt.Sprintf("Delete the %d refused items? They are not sent. (y/n)", refused),
			yes: func(m *Model) tea.Cmd {
				return func() tea.Msg {
					n, err := d.ClearRejected()
					if err != nil {
						return noteMsg{level: style.Bad, text: fmt.Sprintf("Deleted %d, then: %v.", n, err)}
					}
					return noteMsg{level: style.Good, text: fmt.Sprintf("Deleted %d refused items.", n)}
				}
			}}
	}
	return m, nil
}

func (m Model) settingsAct() (tea.Model, tea.Cmd) {
	rows := m.settings()
	r := rows[m.cursor[tabSettings]]
	c := m.data.cfg
	if m.data.cfgErr != nil && (r.id == "auto_update" || r.id == "channel" || r.id == "ams_preview" || r.id == "crash_reports" || r.id == "remote_update") {
		return m, note(style.Bad, fmt.Sprintf("The config cannot be read (%v). Fix it first.", m.data.cfgErr))
	}
	switch r.id {
	case "server":
		m.prompt = &prompt{label: "New server address (https://…)", done: func(m *Model, v string) tea.Cmd {
			if v == "" {
				return nil
			}
			if _, err := api.ParseServer(v); err != nil {
				return note(style.Bad, fmt.Sprintf("%s cannot be used: %v. Nothing was changed.", api.Shown(v), err))
			}
			return m.run("link", "--server", v)
		}}
	case "link":
		return m, m.run("link")
	case "unlink":
		m.ask = &confirm{question: "Unlink this computer? Its token is revoked, and its saved items and history are cleared. (y/n)",
			yes: func(m *Model) tea.Cmd { return m.run("unlink") }}
	case "service":
		svc := m.data.st.Service
		switch {
		case svc.Manager == "" || svc.Manager == service.None || svc.State == service.Managed:
			return m, note(style.Info, r.action)
		case svc.State == service.Missing:
			return m, m.run("service", "install")
		}
		m.ask = &confirm{question: "Uninstall the service? The daemon then stops, and does not start at login or at boot. (y/n)",
			yes: func(m *Model) tea.Cmd { return m.run("service", "uninstall") }}
	case "auto_update":
		on := c.AutoUpdate == nil || !*c.AutoUpdate
		return m, m.save("turn auto-update "+onOff(on), "put this line in it: "+config.Line("auto_update", on),
			func(c *config.Config) (bool, error) { c.AutoUpdate = &on; return true, nil })
	case "channel":
		next := "pre-release"
		if m.channel(c) == "pre-release" {
			next = "stable"
		}
		return m, m.save("switch to the "+next+" channel", "put this line in it: "+config.Line("update_channel", next),
			func(c *config.Config) (bool, error) { c.UpdateChannel = next; return true, nil })
	case "ams_preview":
		on := c.AMSPreview != nil && !*c.AMSPreview
		return m, m.save("turn plate previews "+onOff(on), "put this line in it: "+config.Line("ams_preview", on),
			func(c *config.Config) (bool, error) {
				if on {
					c.AMSPreview = nil
				} else {
					c.AMSPreview = &on
				}
				return true, nil
			})
	case "crash_reports":
		on := !c.CrashReportsOn()
		return m, m.save("turn crash reports "+onOff(on), "put this line in it: "+config.Line("crash_reports", on),
			func(c *config.Config) (bool, error) {
				c.CrashReports = &on
				return true, nil
			})
	case "remote_update":
		on := !c.RemoteUpdateOn()
		return m, m.save("turn remote update "+onOff(on), "put this line in it: "+config.Line("remote_update", on),
			func(c *config.Config) (bool, error) {
				c.RemoteUpdate = &on
				return true, nil
			})
	default:
		return m, note(style.Info, r.action)
	}
	return m, nil
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
