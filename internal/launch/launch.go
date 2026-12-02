// Package launch says how this process was started, for the website's
// scripts page (launch_info in layerdeck_print.py, and
// docs/contracts/bridge-events.md in layerdeck/material): the command with
// its flags, whether a service runs it, its pid and its start time. Values
// that could be secret or private never leave the computer: a flag named
// like a key, code, password, secret, token or credential, any address,
// a URL's user name and password, and a path's folders.
package launch

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/hint"
)

const (
	Redacted   = "REDACTED"
	CommandMax = 256
)

// StartedAt is when this process started, UTC.
var StartedAt = time.Now().UTC().Format("2006-01-02T15:04:05Z")

var (
	secretFlag  = regexp.MustCompile(`(?i)key|code|pass|secret|token|auth|credential|cookie|session`)
	addressFlag = regexp.MustCompile(`(?i)(^|-)(ip|host|address|addr)(\n?$|-)`)
	// Python's $ also matches before one trailing newline, and its \d matches
	// any Unicode decimal digit; the same here, so no address gets through
	// that Python hides.
	addressValue = regexp.MustCompile(`(?i)^\[?[0-9a-f:]*:[0-9a-f:]+\]?\n?$|^\p{Nd}{1,3}(\.\p{Nd}{1,3}){3}(:\p{Nd}+)?\n?$`)
	// bracketPort is "[::1]:8080", which Python 1.6.12 lets through.
	bracketPort = regexp.MustCompile(`(?i)^\[[0-9a-f:.]*:[0-9a-f:.]*\](:\p{Nd}+)?\n?$`)
	// urlScheme is a value urlsplit would read as an http(s) URL.
	urlScheme = regexp.MustCompile(`(?i)^https?://`)
	pathSplit = regexp.MustCompile(`[/\\]`)
)

// RedactArgs is redact_args: a secret or an address becomes REDACTED, a
// path keeps only its file name, a URL keeps its scheme, host and port.
// Flags themselves are kept.
func RedactArgs(args []string) []string {
	out := []string{}
	hide := false
	for _, arg := range args {
		if hide {
			out = append(out, Redacted)
			hide = false
			continue
		}
		if strings.HasPrefix(arg, "--") && len(arg) > 2 {
			name, value, eq := strings.Cut(arg[2:], "=")
			secret := secretFlag.MatchString(name) || addressFlag.MatchString(name)
			switch {
			case eq && secret:
				out = append(out, "--"+name+"="+Redacted)
			case eq:
				out = append(out, "--"+name+"="+plainValue(value))
			default:
				out = append(out, arg)
				hide = secret
			}
			continue
		}
		out = append(out, plainValue(arg))
	}
	return out
}

// plainValue is _plain_value. Two cases are stricter than Python
// (Appendix C): "[::1]:8080" is an address, and an http(s) URL that does
// not parse is hidden whole, because the path rule would keep its user name
// and password.
func plainValue(value string) string {
	if addressValue.MatchString(value) || bracketPort.MatchString(value) {
		return Redacted
	}
	if clean := urlsplitClean(value); urlScheme.MatchString(clean) {
		u, err := url.Parse(clean)
		if err != nil {
			return Redacted
		}
		if u.Host != "" || u.User != nil {
			out := u.Scheme + "://" + strings.ToLower(u.Hostname())
			if port, err := strconv.Atoi(u.Port()); err == nil && port != 0 {
				out += ":" + strconv.Itoa(port)
			}
			return out
		}
	}
	if strings.ContainsAny(value, `/\`) {
		parts := pathSplit.Split(strings.TrimRight(value, `/\`), -1)
		if last := parts[len(parts)-1]; last != "" {
			return last
		}
		return Redacted
	}
	return value
}

// urlsplitClean is what urlsplit does to a value before it reads the scheme:
// it strips leading control characters and spaces, and removes every tab,
// carriage return and line feed. A URL written with them is still a URL.
func urlsplitClean(value string) string {
	value = strings.TrimLeft(value, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\t\n\x0b\x0c\r\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ")
	return strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(value)
}

// Command is launch_command: the program's own name (without its folder)
// and the redacted arguments, shell-quoted, printable ASCII, at most
// CommandMax characters.
func Command(argv []string) string {
	words := []string{filepath.Base(hint.Program())}
	if len(argv) > 1 {
		words = append(words, RedactArgs(argv[1:])...)
	}
	var b strings.Builder
	for _, r := range hint.JoinPOSIX(words) {
		if r < 0x20 || r > 0x7e {
			b.WriteByte('?')
		} else {
			b.WriteRune(r)
		}
	}
	text := b.String()
	if len(text) > CommandMax {
		text = text[:CommandMax-3] + "..."
	}
	return text
}

// Runner is launch_runner: service (a Layerdeck service file started it),
// terminal, or background (no terminal: a container, nohup, a scheduled
// task).
func Runner(getenv func(string) string, stdinIsTerminal bool) string {
	if getenv("LAYERDECK_SERVICE") != "" || strings.HasPrefix(getenv("XPC_SERVICE_NAME"), "app.layerdeck.") {
		return "service"
	}
	if getenv("INVOCATION_ID") != "" && !stdinIsTerminal { // a systemd unit written before 1.6.6
		return "service"
	}
	if stdinIsTerminal {
		return "terminal"
	}
	return "background"
}

// Info is what the event stream sends about this process.
type Info struct {
	Command   string
	Runner    string
	PID       int
	StartedAt string
}

// IsTerminal is Python's isatty(): f is a terminal. A character device
// that is not one, such as /dev/null under a service, is not.
func IsTerminal(f *os.File) bool {
	return f != nil && isTerminal(f.Fd())
}

// Current is launch_info for this process.
func Current() Info {
	return Info{Command: Command(os.Args), Runner: Runner(os.Getenv, IsTerminal(os.Stdin)), PID: os.Getpid(), StartedAt: StartedAt}
}
