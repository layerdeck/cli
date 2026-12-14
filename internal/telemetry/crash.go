// Package telemetry is what the client tells the server about itself:
// its health (always, from the daemon) and crash reports (unless the
// config's crash_reports is false). Neither ever holds free text: no error
// message but a Go runtime error's, no path, host, serial, address,
// token or access code. The wire contract is POST /v1/bridge/health and
// POST /v1/bridge/crashes.
package telemetry

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/version"
)

// Module is this client's module path: its files are sent relative to it.
const Module = "github.com/layerdeck/cli"

// The contract's limits on a crash report.
const (
	MaxFrames     = 64
	MaxMessage    = 300
	MaxFuncLen    = 200
	MaxFileLen    = 200
	MaxCrashBytes = 32 << 10
	// signatureFrames is how many frames the signature covers.
	signatureFrames = 5
)

// Frame is one call of a crash's stack: the function, its file (never an
// absolute path) and the line.
type Frame struct {
	Func string `json:"func"`
	File string `json:"file"`
	Line int    `json:"line"`
}

// Crash is one recovered panic, as POST /v1/bridge/crashes takes it.
type Crash struct {
	ClientID   string  `json:"client_id"`
	Version    string  `json:"version"`
	OS         string  `json:"os"`
	Arch       string  `json:"arch"`
	Worker     string  `json:"worker"`
	Kind       string  `json:"kind"`
	Message    string  `json:"message"`
	Frames     []Frame `json:"frames"`
	OccurredAt string  `json:"occurred_at"`
}

// NameRE is a worker's name: its kind, never a serial, host or path.
var NameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)

// Capture reports the panic r of worker, unless the config turns crash
// reports off: it builds the report and queues it for the daemon to send.
// Call it from the deferred function that recovered r, before it returns,
// so that the stack is still the panic's. It never panics and never
// fails: a report that cannot be made is dropped, with a log line.
func Capture(worker string, r any) {
	defer func() {
		if p := recover(); p != nil {
			logx.Warnf("a crash report could not be made (%T); none is sent", p)
		}
	}()
	cfg, err := config.Load()
	if err != nil || !cfg.CrashReportsOn() {
		return
	}
	now := time.Now()
	c := Build(worker, r, stack(), now)
	if ok, err := DefaultQueue().Record(c, now); err != nil {
		logx.Warnf("a crash report could not be saved (%v); none is sent", err)
	} else if ok {
		logx.Infof("a crash report of %s is saved; the daemon sends it", c.Worker)
	}
}

// stack is the calling goroutine's program counters, Capture's own frames
// included: Build drops everything up to the panic.
func stack() []uintptr {
	pcs := make([]uintptr, MaxFrames+32)
	return pcs[:runtime.Callers(1, pcs)]
}

// Build is the report of the panic r of worker, at now, with the frames of
// pcs that follow the panic: the frames of the recovering code and of the
// runtime's panic machinery are left out, so the first frame is the one
// that panicked.
func Build(worker string, r any, pcs []uintptr, now time.Time) Crash {
	if !NameRE.MatchString(worker) {
		worker = "unknown"
	}
	return Crash{
		Version: version.Version, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Worker: worker, Kind: "panic", Message: Message(r),
		Frames: afterPanic(pcs), OccurredAt: now.UTC().Format(time.RFC3339),
	}
}

// Message is the text sent for the panic value r: a Go runtime error's
// own text, at most MaxMessage characters, and nothing for any other
// value, which could hold part of a request.
func Message(r any) string {
	re, ok := r.(runtime.Error)
	if !ok {
		return ""
	}
	msg := re.Error()
	if rs := []rune(msg); len(rs) > MaxMessage {
		msg = string(rs[:MaxMessage])
	}
	return msg
}

// afterPanic is the frames of pcs after the runtime's panic: from the
// first frame past runtime.gopanic and the runtime frames that raised it
// (runtime.panicIndex, runtime.sigpanic). Without a gopanic frame, every
// frame is kept.
func afterPanic(pcs []uintptr) []Frame {
	var all []runtime.Frame
	frames := runtime.CallersFrames(pcs)
	for {
		f, more := frames.Next()
		all = append(all, f)
		if !more {
			break
		}
	}
	start := 0
	for i, f := range all {
		if f.Function == "runtime.gopanic" {
			start = i + 1
			break
		}
	}
	for start < len(all) && strings.HasPrefix(all[start].Function, "runtime.") && start > 0 {
		start++
	}
	var out []Frame
	for _, f := range all[start:] {
		if f.Function == "" && f.File == "" {
			continue
		}
		if len(out) == MaxFrames {
			break
		}
		out = append(out, Frame{Func: clip(f.Function, MaxFuncLen), File: clip(FilePath(f.Function, f.File), MaxFileLen), Line: f.Line})
	}
	return out
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// FilePath is a frame's file as the contract sends it, worked out from
// the function's package and the file's base name only, so that no part
// of a folder on this computer is ever sent:
//
//   - this module's: module-relative, "internal/ams/daemon.go";
//   - the standard library's: "<go>/runtime/panic.go";
//   - a dependency's: "<dep>/golang.org/x/crypto/ssh/client.go", the
//     module path without its version, then the package's folder in it.
//
// A main package is this module's command: "cmd/<name>/<file>".
func FilePath(function, file string) string {
	base := baseName(file)
	if base == "" {
		base = "unknown"
	}
	pkg := packageOf(function)
	switch {
	case pkg == "":
		return "<unknown>/" + base
	case pkg == "main":
		if dir := baseName(dirName(file)); dir != "" && baseName(dirName(dirName(file))) == "cmd" {
			return "cmd/" + dir + "/" + base
		}
		return "cmd/" + base
	case pkg == Module:
		return base
	case strings.HasPrefix(pkg, Module+"/"):
		return strings.TrimPrefix(pkg, Module+"/") + "/" + base
	case stdlib(pkg):
		return "<go>/" + pkg + "/" + base
	}
	if dep, ok := fromModuleCache(file); ok {
		return dep
	}
	return "<dep>/" + pkg + "/" + base
}

// fromModuleCache is a dependency's file in the module cache
// (".../pkg/mod/<module>@<version>/<dir>/<file>") as
// "<dep>/<module>/<dir>/<file>": the module path the cache spells, never
// the folders before it or the version.
func fromModuleCache(file string) (string, bool) {
	f := strings.ReplaceAll(file, `\`, "/")
	i := strings.LastIndex(f, "/pkg/mod/")
	if i < 0 {
		return "", false
	}
	rest := f[i+len("/pkg/mod/"):]
	at := strings.IndexByte(rest, '@')
	if at <= 0 {
		return "", false
	}
	slash := strings.IndexByte(rest[at:], '/')
	if slash < 0 {
		return "", false
	}
	return "<dep>/" + unescapeModule(rest[:at]) + rest[at+slash:], true
}

// unescapeModule undoes the module cache's case escape: "!x" is "X".
func unescapeModule(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if p[i] == '!' && i+1 < len(p) {
			i++
			b.WriteString(strings.ToUpper(p[i : i+1]))
			continue
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

// baseName and dirName split a path on either separator: a Windows build
// may record backslashes.
func baseName(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	if p == "" {
		return ""
	}
	return path.Base(p)
}

func dirName(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	if p == "" || !strings.Contains(p, "/") {
		return ""
	}
	return path.Dir(p)
}

// stdlib reports whether pkg is the standard library's: its first
// element has no dot.
func stdlib(pkg string) bool {
	first, _, _ := strings.Cut(pkg, "/")
	return !strings.Contains(first, ".")
}

// packageOf is the import path of the package a function belongs to:
// "github.com/layerdeck/cli/internal/ams" for
// "github.com/layerdeck/cli/internal/ams.(*Daemon).apply". The runtime
// writes a dot in a package path's last element as %2e
// ("github.com/eclipse/paho%2emqtt%2egolang.NewClient"), so the package
// ends at the first dot after the last slash, and %2e is a dot again.
func packageOf(function string) string {
	if function == "" {
		return ""
	}
	return strings.ReplaceAll(cutPackage(function), "%2e", ".")
}

// cutPackage is s up to the first dot after its last slash. A slash
// inside brackets (a generic's type argument) does not count.
func cutPackage(s string) string {
	end := len(s)
	if i := strings.IndexByte(s, '['); i >= 0 {
		end = i
	}
	slash := strings.LastIndexByte(s[:end], '/')
	dot := strings.IndexByte(s[slash+1:], '.')
	if dot < 0 {
		return s[:end]
	}
	return s[:slash+1+dot]
}

// Signature is the server's mark of a crash: sha256 of the version, the
// worker and the first five frames.
func Signature(c Crash) string {
	h := sha256.New()
	_, _ = fmt.Fprint(h, c.Version, c.Worker)
	for i, f := range c.Frames {
		if i == signatureFrames {
			break
		}
		_, _ = fmt.Fprint(h, f.Func, f.File, f.Line)
	}
	return hex.EncodeToString(h.Sum(nil))
}
