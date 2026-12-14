package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
)

const uninstallUsage = `usage: layerdeck uninstall [--dry-run] [--yes]

Removes the Layerdeck client from this computer, all of it:

  1. the background service: stopped and removed, as service uninstall does.
  2. the config folder, with the token and the printers' access codes.
  3. the state folder: the saved items waiting to be sent, the local
     history and the learned printer addresses.
  4. this binary: its whole install folder when it is the installer's
     (~/layerdeck, on Windows %LOCALAPPDATA%\Layerdeck\bin, inside the
     config folder), else this file only.
  5. Linux and macOS: ~/.local/bin/layerdeck, only when it is a link to
     this binary. macOS: the service's log ~/Library/Logs/layerdeck.log.
     Windows: the %LOCALAPPDATA%\Layerdeck\bin entry in your PATH.

It lists what it removes and asks first. Nothing else is touched: a
binary from the Nix store, Homebrew or a folder you cannot write stays (remove
it the way it was installed), and so does a file given with --config outside
the config folder.

Windows cannot delete a running program, so the last step there (this
binary, its folder and the PATH entry) runs in a hidden PowerShell that
starts when this command ends. Uninstall prints the line to run by hand in
case it could not.

The token is not revoked: revoke it on the website, on the Scripts page.
To revoke it from here first, run unlink before uninstall.

  --dry-run  list what would be removed, and remove nothing
  --yes      remove without asking. Needed without a terminal

Exit 0 when everything listed is gone (or scheduled, on Windows), 1 when
something could not be removed or you answered no, 2 on a usage error.
`

// These are replaced by tests: whether a person can answer, where the
// answer comes from, whether a daemon still runs, and how the Windows
// final step is started.
var (
	uninstallTerminal                     = func() bool { return launch.IsTerminal(os.Stdin) }
	uninstallInput    io.Reader           = os.Stdin
	uninstallDaemon                       = daemonRuns
	uninstallSpawn                        = spawnHidden
	uninstallPID                          = os.Getpid
	uninstallWait                         = 5 * time.Second
	uninstallManaged  func(string) string = update.Managed
)

// The files install.sh and install.ps1 put down, and the hook's log beside
// the binary (printhook.LogPath).
const (
	unixInstallFolder = "layerdeck"
	hookLog           = "layerdeck_print.log"
	// windowsPathEntry is the PATH entry install.ps1 writes, as stored.
	windowsPathEntry = `%LOCALAPPDATA%\Layerdeck\bin`
)

// removal is one path uninstall deletes.
type removal struct {
	Path string
	What string
	Tree bool // a folder, deleted with everything in it
}

// uninstallIn is what the plan is made from: this computer, as the client
// itself resolves it.
type uninstallIn struct {
	GOOS       string
	Home       string
	Program    string // this binary, absolute, symlinks resolved (hint.Program)
	ConfigDir  string // config.Dir
	ConfigFile string // config.Path, absolute
	StateDir   string // state.Dir
	Managed    string // why Program may not be deleted (update.Managed), or ""
}

// uninstallPlan is what uninstall removes and what it leaves, with why.
type uninstallPlan struct {
	Remove []removal
	Leave  []string
	// PathEntry: Windows, take install.ps1's entry out of the user's PATH.
	PathEntry bool
	// InstallDir is the installer's folder for this system.
	InstallDir string
}

// installDir is the folder install.sh or install.ps1 puts the binary in:
// ~/layerdeck, or the config folder's bin on Windows (install.ps1 uses
// %LOCALAPPDATA%\Layerdeck\bin and config.Dir is %LOCALAPPDATA%\Layerdeck).
func installDir(in uninstallIn) string {
	if in.GOOS == "windows" {
		return filepath.Join(in.ConfigDir, "bin")
	}
	return filepath.Join(in.Home, unixInstallFolder)
}

// resolved is path with its symlinks resolved when it exists, else clean.
func resolved(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return filepath.Clean(path)
}

func samePath(goos, a, b string) bool {
	a, b = resolved(a), resolved(b)
	if goos == "windows" || goos == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// within reports whether path is dir or inside it.
func within(goos, path, dir string) bool {
	rel, err := filepath.Rel(resolved(dir), resolved(path))
	if err != nil {
		return false
	}
	if goos == "windows" || goos == "darwin" {
		if r2, err := filepath.Rel(strings.ToLower(resolved(dir)), strings.ToLower(resolved(path))); err == nil {
			rel = r2
		}
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// safeTree reports whether a whole folder may be deleted: it is absolute,
// is neither the root nor the home folder nor above it, and is named as
// the client names its folders: layerdeck, or state or bin inside one.
func safeTree(goos, dir, home string) bool {
	if !filepath.IsAbs(dir) || filepath.Dir(dir) == dir || within(goos, home, dir) {
		return false
	}
	ours := func(name string) bool { return strings.EqualFold(name, "layerdeck") }
	base := filepath.Base(dir)
	return ours(base) || ((base == "state" || base == "bin") && ours(filepath.Base(filepath.Dir(dir))))
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// planUninstall works out what uninstall removes. It reads the file
// system, and changes nothing.
func planUninstall(in uninstallIn) uninstallPlan {
	p := uninstallPlan{InstallDir: installDir(in)}
	tree := func(dir, what string) {
		switch {
		case !exists(dir):
		case !safeTree(in.GOOS, dir, in.Home):
			p.Leave = append(p.Leave, fmt.Sprintf("%s (%s): not a Layerdeck folder name, so it is not deleted. Remove it yourself", dir, what))
		default:
			p.Remove = append(p.Remove, removal{Path: dir, What: what, Tree: true})
		}
	}
	file := func(path, what string) {
		if exists(path) {
			p.Remove = append(p.Remove, removal{Path: path, What: what})
		}
	}
	covered := func(path string) bool {
		for _, r := range p.Remove {
			if r.Tree && within(in.GOOS, path, r.Path) {
				return true
			}
		}
		return false
	}

	if in.GOOS == "windows" {
		tree(in.ConfigDir, "the config, the state and the installed binaries: the token and the printers' access codes, the saved items, the local history")
	} else {
		tree(in.ConfigDir, "the config: the token and the printers' access codes")
	}
	if !covered(in.StateDir) {
		tree(in.StateDir, "the state: the saved items waiting to be sent, the local history, the learned printer addresses")
	}
	if in.ConfigFile != "" && !covered(in.ConfigFile) && exists(in.ConfigFile) {
		p.Leave = append(p.Leave, in.ConfigFile+" (the config given with --config): not in the config folder. Remove it yourself")
	}
	if in.GOOS == "darwin" {
		file(service.LaunchdLog(service.Env{Home: in.Home}), "the background service's log")
	}

	exe := in.Program
	switch {
	case in.Managed != "":
		p.Leave = append(p.Leave, exe+" (this binary): "+in.Managed)
	case samePath(in.GOOS, filepath.Dir(exe), p.InstallDir):
		if !covered(p.InstallDir) {
			tree(p.InstallDir, "the install folder: this binary and the slicer hook's log")
		}
	case !covered(exe):
		file(exe, "this binary")
		dir := filepath.Dir(exe)
		file(filepath.Join(dir, hookLog), "the slicer hook's log beside it")
		if in.GOOS == "windows" {
			bg := filepath.Join(dir, update.BgName)
			file(bg, "the background service's launcher beside it")
			for _, old := range leftovers(exe, bg) {
				file(old, "a copy an update renamed aside")
			}
		}
	}

	if in.GOOS == "windows" {
		p.PathEntry = true
		return p
	}
	link := filepath.Join(in.Home, ".local", "bin", "layerdeck")
	switch fi, err := os.Lstat(link); {
	case err != nil:
	case fi.Mode()&fs.ModeSymlink == 0:
		p.Leave = append(p.Leave, link+": a file, not a link to this binary")
	case linksTo(link, exe):
		p.Remove = append(p.Remove, removal{Path: link, What: "the link to this binary"})
	default:
		p.Leave = append(p.Leave, link+": a link to another file, not to this binary")
	}
	return p
}

// linksTo reports whether link, a symlink, names exe: resolved, or by its
// own target when that is gone (the binary deleted already).
func linksTo(link, exe string) bool {
	if real, err := filepath.EvalSymlinks(link); err == nil {
		return real == exe
	}
	target, err := os.Readlink(link)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	return filepath.Clean(target) == exe
}

// leftovers are the copies an update renamed aside on Windows: NAME.old
// and NAME.old-N beside each of targets.
func leftovers(targets ...string) []string {
	var out []string
	for _, t := range targets {
		entries, err := os.ReadDir(filepath.Dir(t))
		if err != nil {
			continue
		}
		prefix := filepath.Base(t) + update.OldSuffix
		for _, e := range entries {
			if name := e.Name(); name == prefix || strings.HasPrefix(name, prefix+"-") {
				out = append(out, filepath.Join(filepath.Dir(t), name))
			}
		}
	}
	return out
}

// thisComputer is the plan's input for this run.
func thisComputer() uninstallIn {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	cfgFile := config.Path()
	if abs, err := filepath.Abs(cfgFile); err == nil {
		cfgFile = abs
	}
	exe := hint.Program()
	return uninstallIn{
		GOOS: serviceGOOS, Home: home, Program: exe,
		ConfigDir: config.Dir(), ConfigFile: cfgFile, StateDir: state.Dir(),
		Managed: uninstallManaged(exe),
	}
}

// runUninstall is layerdeck uninstall.
func runUninstall(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	dryRun, yes := false, false
	for _, a := range args {
		switch a {
		case "-h", "--help":
			fmt.Fprint(stdout, uninstallUsage)
			return 0
		case "--dry-run", "-n":
			dryRun = true
		case "--yes", "-y":
			yes = true
		default:
			usageError(stderr, "layerdeck uninstall: ", fmt.Sprintf("unknown argument %q", a), uninstallUsage)
			return 2
		}
	}
	in := thisComputer()
	plan := planUninstall(in)
	cfg, _ := config.LoadReadOnly()
	revoke := revokePage(cfg)

	o, e := lines(stdout), lines(stderr)
	m := serviceManager(stdout, stderr)
	var svc string
	if m != nil {
		st := serviceStatus(ctx)
		switch st.State {
		case service.Managed:
			e.Error("layerdeck uninstall: ", fmt.Sprintf("the background service %s is managed outside Layerdeck (%s)", m.Unit(), st.Path),
				out.Fix{Text: "Remove it where it is configured, then run uninstall again. Nothing was removed"})
			return 1
		case service.Installed:
			svc = m.Unit()
		}
	}

	printPlan(o, svc, plan, revoke)
	if dryRun {
		o.Line(style.Info, "Dry run: nothing was removed", "--dry-run: nothing was removed")
		return 0
	}
	if !yes {
		if !uninstallTerminal() {
			e.Error("layerdeck uninstall: ", "there is no terminal to ask in, so nothing was removed",
				out.Try("To remove all of the above, run", hint.Command("uninstall", "--yes")))
			return 2
		}
		if !askYesNo(bufio.NewReader(uninstallInput), stdout)("Remove all of this?", false) {
			o.Info("nothing was removed")
			return 1
		}
	}

	// Uninstall even when the status found no unit: it may have missed
	// one (no user bus over SSH), and with none it only says so.
	if m != nil {
		if err := m.Uninstall(ctx); err != nil {
			e.Error("layerdeck uninstall: ", err.Error()+". Nothing else was removed", out.Fix{})
			return 1
		}
	}
	if daemonStillRuns(ctx) {
		e.Line(style.Bad, "A Layerdeck daemon still runs, started outside the service (in a terminal?). Nothing else was removed",
			fmt.Sprintf("layerdeck uninstall: a Layerdeck daemon still runs, started outside the service (in a terminal?). Stop it, then run: %s. Nothing else was removed",
				hint.Command("uninstall")))
		if e.IsStyled() {
			e.Try(out.Try("Stop it, then run", hint.Command("uninstall")))
		}
		return 1
	}

	ok := true
	for _, r := range plan.Remove {
		var err error
		if r.Tree {
			err = os.RemoveAll(r.Path)
		} else {
			err = os.Remove(r.Path)
		}
		switch {
		case err == nil || errors.Is(err, fs.ErrNotExist):
			o.Success("removed " + r.Path)
		case in.GOOS == "windows":
			// The running binary, at least, is still there: the final
			// step deletes what is left once this process has ended.
		default:
			ok = false
			e.Error("", fmt.Sprintf("could not remove %s (%v)", r.Path, err), out.Fix{Text: "Remove it yourself"})
		}
	}
	if in.GOOS == "windows" {
		var left []string
		for _, r := range plan.Remove {
			if exists(r.Path) {
				left = append(left, r.Path)
			}
		}
		script := windowsFinalStep(uninstallPID(), left, plan.InstallDir)
		if err := uninstallSpawn(script); err != nil {
			ok = false
			e.Fail(fmt.Sprintf("could not start the last step (%v). Once this command has ended, finish it in PowerShell with:\n  powershell -NoProfile -EncodedCommand %s",
				err, encodePowerShell(windowsFinalStep(0, left, plan.InstallDir))))
		} else if len(left) > 0 {
			o.Info(fmt.Sprintf("Windows deletes %s once this command has ended, and takes %s out of your PATH. If anything is still there in a minute, run in PowerShell:\n  %s",
				strings.Join(left, " and "), windowsPathEntry, removeItemLine(left)))
		} else {
			o.Info(fmt.Sprintf("Windows takes %s out of your PATH once this command has ended", windowsPathEntry))
		}
	}
	o.Info("this computer's token stays valid until you revoke it on the website: " + revoke)
	if ok {
		return 0
	}
	return 1
}

// daemonStillRuns waits up to uninstallWait for a daemon to let go of the
// control socket: a service that was just stopped may take a moment.
func daemonStillRuns(ctx context.Context) bool {
	deadline := time.Now().Add(uninstallWait)
	for {
		if !uninstallDaemon(ctx) {
			return false
		}
		if time.Now().After(deadline) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// printPlan says what uninstall removes and what it leaves.
func printPlan(o *out.Out, unit string, p uninstallPlan, revoke string) {
	w, st := o.Writer(), o.Style()
	item := func(text, what string) {
		line := "  " + out.Highlight(st, text)
		if what != "" {
			line += "  " + st.Dim("("+what+")")
		}
		fmt.Fprintln(w, line)
	}
	o.Heading("layerdeck uninstall removes:")
	if unit != "" {
		item("the background service "+unit+" (stopped, then removed)", "")
	}
	for _, r := range p.Remove {
		item(r.Path, r.What)
	}
	if p.PathEntry {
		item(windowsPathEntry+" in your PATH", "")
	}
	if unit == "" && len(p.Remove) == 0 && !p.PathEntry {
		item("nothing: no Layerdeck service, folder or binary was found", "")
	}
	if unit == "" {
		o.Info("No background service is installed.")
	}
	if len(p.Leave) > 0 {
		o.Heading("It leaves:")
		for _, l := range p.Leave {
			item(l, "")
		}
	}
	o.Info("It does not revoke this computer's token: revoke it on the website, " + revoke)
}

// psQuote is s as a PowerShell single-quoted string.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func removeItemLine(paths []string) string {
	quoted := make([]string, len(paths))
	for i, p := range paths {
		quoted[i] = psQuote(p)
	}
	return "Remove-Item -Recurse -Force -LiteralPath " + strings.Join(quoted, ", ")
}

// windowsFinalStep is the PowerShell that finishes an uninstall on
// Windows: it takes install.ps1's entry (as stored, or expanded: binDir)
// out of the user's PATH, read and written unexpanded, and tells Windows
// it changed, as the website's cleanup line does; then it waits for pid
// (0: none) to end and deletes paths, trying for 30 s while a file is
// still in use.
func windowsFinalStep(pid int, paths []string, binDir string) string {
	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'SilentlyContinue'\n")
	b.WriteString("$k = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)\n")
	fmt.Fprintf(&b, "$k.SetValue('Path', (($k.GetValue('Path', '', 'DoNotExpandEnvironmentNames') -split ';') | Where-Object { $_ -and $_ -ne %s -and $_ -ne %s }) -join ';', 'ExpandString')\n", //tui-text:allow PowerShell
		psQuote(windowsPathEntry), psQuote(binDir))
	b.WriteString("$k.Close()\n")
	b.WriteString("[Environment]::SetEnvironmentVariable('LayerdeckPathChanged', $null, 'User')\n")
	if pid > 0 {
		fmt.Fprintf(&b, "Wait-Process -Id %d -Timeout 60\n", pid)
	}
	if len(paths) > 0 {
		quoted := make([]string, len(paths))
		for i, p := range paths {
			quoted[i] = psQuote(p)
		}
		fmt.Fprintf(&b, "$paths = @(%s)\n", strings.Join(quoted, ", "))
		b.WriteString("for ($i = 0; $i -lt 30; $i++) {\n") //tui-text:allow PowerShell
		b.WriteString("  $left = @($paths | Where-Object { Test-Path -LiteralPath $_ })\n")
		b.WriteString("  if ($left.Count -eq 0) { break }\n")
		b.WriteString("  $left | ForEach-Object { Remove-Item -LiteralPath $_ -Recurse -Force }\n")
		b.WriteString("  Start-Sleep -Seconds 1\n")
		b.WriteString("}\n")
	}
	return b.String()
}

// encodePowerShell is script for powershell -EncodedCommand: UTF-16LE,
// base64. It needs no quoting on any command line.
func encodePowerShell(script string) string {
	units := utf16.Encode([]rune(script))
	raw := make([]byte, 2*len(units))
	for i, u := range units {
		raw[2*i], raw[2*i+1] = byte(u), byte(u>>8)
	}
	return base64.StdEncoding.EncodeToString(raw)
}
