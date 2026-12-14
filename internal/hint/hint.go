// Package hint builds every command the client tells a person to run
// (command_for in layerdeck_print.py): the full path of the running
// binary, then the words, quoted the way a person types them on this OS. A
// copied command then always works where it is printed, from a folder with
// spaces in its name too.
package hint

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
)

var (
	mu       sync.RWMutex
	override string
	cfgFile  string
)

// Program is the running binary's full path, symlinks resolved.
func Program() string {
	mu.RLock()
	o := override
	mu.RUnlock()
	if o != "" {
		return o
	}
	exe, err := os.Executable()
	if err != nil {
		return "layerdeck"
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		return real
	}
	return exe
}

// SetProgram makes Program return path until restore is called.
func SetProgram(path string) (restore func()) {
	mu.Lock()
	old := override
	override = path
	mu.Unlock()
	return func() {
		mu.Lock()
		override = old
		mu.Unlock()
	}
}

// SetConfig makes every Command carry --config file (an absolute path)
// right after the program until restore is called. main calls it when
// --config is given: a command copied from a message must act on the same
// config it was printed for, not on the default one.
func SetConfig(file string) (restore func()) {
	mu.Lock()
	old := cfgFile
	cfgFile = file
	mu.Unlock()
	return func() {
		mu.Lock()
		cfgFile = old
		mu.Unlock()
	}
}

// Command is the command a person types to run the binary with words. No
// words is the slicer hook's post-processing line. When --config was given
// the command carries it, after the program.
func Command(words ...string) string {
	argv := Argv(words...)
	if runtime.GOOS == "windows" {
		return JoinWindows(argv)
	}
	return JoinPOSIX(argv)
}

// Argv is Command as its words, to run it: the program, --config FILE
// when one was given, then words.
func Argv(words ...string) []string {
	mu.RLock()
	file := cfgFile
	mu.RUnlock()
	argv := []string{Program()}
	if file != "" {
		argv = append(argv, "--config", file)
	}
	return append(argv, words...)
}

// NotLinked is not_linked_message.
func NotLinked() string { return "this computer is not linked yet. Link it with: " + Command("link") }

// RejectedToken is rejected_token_message: the server answered 401 to the
// saved token.
func RejectedToken() string {
	return "the server rejected this computer's token (revoked?). Relink with: " + Command("link")
}

var unsafePOSIX = regexp.MustCompile(`[^A-Za-z0-9_@%+=:,./-]`)

// quotePOSIX is shlex.quote.
func quotePOSIX(s string) string {
	if s == "" {
		return "''"
	}
	if !unsafePOSIX.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// JoinPOSIX is shlex.join.
func JoinPOSIX(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = quotePOSIX(a)
	}
	return strings.Join(parts, " ")
}

// JoinWindows is subprocess.list2cmdline: an argument with a space or a
// tab, or an empty one, is put in double quotes; backslashes are doubled
// only before a double quote, and a double quote is escaped.
func JoinWindows(argv []string) string {
	var b strings.Builder
	for i, arg := range argv {
		if i > 0 {
			b.WriteByte(' ')
		}
		quote := arg == "" || strings.ContainsAny(arg, " \t")
		if quote {
			b.WriteByte('"')
		}
		backslashes := 0
		for _, c := range arg {
			switch c {
			case '\\':
				backslashes++
			case '"':
				b.WriteString(strings.Repeat(`\`, backslashes*2))
				backslashes = 0
				b.WriteString(`\"`)
			default:
				b.WriteString(strings.Repeat(`\`, backslashes))
				backslashes = 0
				b.WriteRune(c)
			}
		}
		b.WriteString(strings.Repeat(`\`, backslashes))
		if quote {
			b.WriteString(strings.Repeat(`\`, backslashes))
			b.WriteByte('"')
		}
	}
	return b.String()
}

// RemoteUpdate says what an update started from the website does.
const RemoteUpdate = "It installs the newest signed release of this computer's channel, checked as layerdeck update checks it. " +
	"The website names no version, address or command."

// CrashReports says what a crash report holds, where a person turns them
// off: layerdeck init, the status screen's Settings, and config --help.
const CrashReports = "A crash report holds this version, the system (Linux, macOS or Windows, and the processor), which part crashed, " +
	"the Go error text for a runtime error, and the function names with line numbers. " +
	"Never a token, an access code, a path, a serial or what a file holds."
