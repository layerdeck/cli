package main

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/state"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
}

// realTemp is a temp folder with its symlinks resolved (macOS's /var is
// /private/var), as hint.Program resolves the binary's path.
func realTemp(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// unixComputer is an install.sh install in a temp home: the binary in
// ~/layerdeck, the config, the state, and the ~/.local/bin link.
func unixComputer(t *testing.T, goos string) uninstallIn {
	t.Helper()
	home := realTemp(t)
	in := uninstallIn{
		GOOS: goos, Home: home, Program: filepath.Join(home, "layerdeck", "layerdeck"),
		ConfigDir: filepath.Join(home, ".config", "layerdeck"),
		StateDir:  filepath.Join(home, ".local", "state", "layerdeck"),
	}
	in.ConfigFile = filepath.Join(in.ConfigDir, "config.v2.json")
	touch(t, in.Program)
	touch(t, in.ConfigFile)
	touch(t, filepath.Join(in.StateDir, "outbox", "a.json"))
	return in
}

func paths(p uninstallPlan) []string {
	var out []string
	for _, r := range p.Remove {
		out = append(out, r.Path)
	}
	return out
}

func TestUninstallRemovesTheInstallersFoldersAndTheLinkToThisBinary(t *testing.T) {
	in := unixComputer(t, "linux")
	link := filepath.Join(in.Home, ".local", "bin", "layerdeck")
	symlink(t, in.Program, link)
	p := planUninstall(in)
	want := []string{in.ConfigDir, in.StateDir, filepath.Join(in.Home, "layerdeck"), link}
	if got := paths(p); !slices.Equal(got, want) {
		t.Errorf("removes %q, want %q", got, want)
	}
	if len(p.Leave) != 0 || p.PathEntry {
		t.Errorf("leaves %q, path entry %v", p.Leave, p.PathEntry)
	}
	for _, r := range p.Remove {
		if r.Path == link && r.Tree {
			t.Errorf("the link is removed as a folder")
		}
	}
}

func TestUninstallLeavesALocalBinFileThatIsNotALinkToThisBinary(t *testing.T) {
	cases := map[string]func(in uninstallIn, link string){
		"a file": func(_ uninstallIn, link string) { touch(t, link) },
		"a link elsewhere": func(in uninstallIn, link string) {
			other := filepath.Join(in.Home, "other", "layerdeck")
			touch(t, other)
			symlink(t, other, link)
		},
	}
	for name, make := range cases {
		t.Run(name, func(t *testing.T) {
			in := unixComputer(t, "linux")
			link := filepath.Join(in.Home, ".local", "bin", "layerdeck")
			make(in, link)
			p := planUninstall(in)
			if slices.Contains(paths(p), link) {
				t.Errorf("removes %s", link)
			}
			if len(p.Leave) != 1 || !strings.HasPrefix(p.Leave[0], link+": ") {
				t.Errorf("leaves %q", p.Leave)
			}
			if !exists(link) {
				t.Errorf("planning removed %s", link)
			}
		})
	}
}

func TestUninstallRemovesADanglingLinkThatNamedThisBinary(t *testing.T) {
	in := unixComputer(t, "darwin")
	link := filepath.Join(in.Home, ".local", "bin", "layerdeck")
	symlink(t, in.Program, link)
	if err := os.Remove(in.Program); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(paths(planUninstall(in)), link) {
		t.Errorf("the link to the deleted binary stays")
	}
}

func TestUninstallOnMacOSRemovesTheServiceLog(t *testing.T) {
	in := unixComputer(t, "darwin")
	in.StateDir = filepath.Join(in.Home, "Library", "Application Support", "Layerdeck")
	touch(t, filepath.Join(in.StateDir, "history.json"))
	log := filepath.Join(in.Home, "Library", "Logs", "layerdeck.log")
	touch(t, log)
	got := paths(planUninstall(in))
	if !slices.Contains(got, log) || !slices.Contains(got, in.StateDir) {
		t.Errorf("removes %q", got)
	}
}

func TestUninstallOfABinaryOutsideTheInstallFolderRemovesOnlyItsFiles(t *testing.T) {
	in := unixComputer(t, "linux")
	in.Program = filepath.Join(in.Home, "bin", "layerdeck")
	touch(t, in.Program)
	touch(t, filepath.Join(in.Home, "bin", "layerdeck_print.log"))
	touch(t, filepath.Join(in.Home, "bin", "other-tool"))
	got := paths(planUninstall(in))
	want := []string{in.ConfigDir, in.StateDir, in.Program, filepath.Join(in.Home, "bin", "layerdeck_print.log")}
	if !slices.Equal(got, want) {
		t.Errorf("removes %q, want %q", got, want)
	}
}

func TestUninstallLeavesAManagedBinary(t *testing.T) {
	in := unixComputer(t, "linux")
	in.Managed = "it is in the Nix store"
	p := planUninstall(in)
	if got := paths(p); !slices.Equal(got, []string{in.ConfigDir, in.StateDir}) {
		t.Errorf("removes %q", got)
	}
	if len(p.Leave) != 1 || !strings.Contains(p.Leave[0], "Nix store") {
		t.Errorf("leaves %q", p.Leave)
	}
}

func TestUninstallLeavesAConfigGivenOutsideTheConfigFolder(t *testing.T) {
	in := unixComputer(t, "linux")
	in.ConfigFile = filepath.Join(in.Home, "elsewhere", "my.json")
	touch(t, in.ConfigFile)
	p := planUninstall(in)
	if slices.Contains(paths(p), in.ConfigFile) || len(p.Leave) != 1 || !strings.HasPrefix(p.Leave[0], in.ConfigFile) {
		t.Errorf("removes %q, leaves %q", paths(p), p.Leave)
	}
}

func TestUninstallOnWindowsRemovesTheLayerdeckFolderAndThePathEntry(t *testing.T) {
	home := realTemp(t)
	local := filepath.Join(home, "AppData", "Local", "Layerdeck")
	in := uninstallIn{
		GOOS: "windows", Home: home, Program: filepath.Join(local, "bin", "layerdeck.exe"),
		ConfigDir: local, ConfigFile: filepath.Join(local, "config.v2.json"), StateDir: filepath.Join(local, "state"),
	}
	touch(t, in.Program)
	touch(t, filepath.Join(local, "bin", "layerdeck-bg.exe"))
	touch(t, in.ConfigFile)
	touch(t, filepath.Join(in.StateDir, "outbox", "a.json"))
	p := planUninstall(in)
	if got := paths(p); !slices.Equal(got, []string{local}) || !p.PathEntry || p.InstallDir != filepath.Join(local, "bin") {
		t.Errorf("removes %q, path entry %v, install folder %s", got, p.PathEntry, p.InstallDir)
	}

	// A binary kept elsewhere goes with its launcher and the copies an
	// update renamed aside, and nothing else in its folder.
	other := filepath.Join(home, "tools")
	in.Program = filepath.Join(other, "layerdeck.exe")
	for _, name := range []string{"layerdeck.exe", "layerdeck-bg.exe", "layerdeck.exe.old", "layerdeck-bg.exe.old-2", "notes.txt", "layerdeck.exe.older"} {
		touch(t, filepath.Join(other, name))
	}
	want := []string{local, in.Program, filepath.Join(other, "layerdeck-bg.exe"), filepath.Join(other, "layerdeck.exe.old"), filepath.Join(other, "layerdeck-bg.exe.old-2")}
	if got := paths(planUninstall(in)); !slices.Equal(got, want) {
		t.Errorf("removes %q, want %q", got, want)
	}
}

func TestUninstallNeverDeletesAFolderWithAStrangeName(t *testing.T) {
	home := realTemp(t)
	for _, c := range []struct {
		dir string
		ok  bool
	}{
		{filepath.Join(home, ".config", "layerdeck"), true},
		{filepath.Join(home, "AppData", "Local", "Layerdeck"), true},
		{filepath.Join(home, "AppData", "Local", "Layerdeck", "state"), true},
		{filepath.Join(home, "layerdeck", "bin"), true},
		{home, false},
		{filepath.Dir(home), false},
		{string(filepath.Separator), false},
		{filepath.Join(home, ".config"), false},
		{filepath.Join(home, "state"), false},
		{"layerdeck", false},
	} {
		if got := safeTree(runtime.GOOS, c.dir, home); got != c.ok {
			t.Errorf("safeTree(%s) = %v, want %v", c.dir, got, c.ok)
		}
	}
	// A config folder XDG_CONFIG_HOME put at the home folder is left.
	in := unixComputer(t, "linux")
	in.ConfigDir = in.Home
	p := planUninstall(in)
	if slices.Contains(paths(p), in.Home) || len(p.Leave) == 0 {
		t.Errorf("removes %q, leaves %q", paths(p), p.Leave)
	}
}

func TestTheWindowsFinalStepQuotesPathsAndWaitsForThisProcess(t *testing.T) {
	script := windowsFinalStep(4242, []string{`C:\Users\O'Neil\AppData\Local\Layerdeck`}, `C:\Users\O'Neil\AppData\Local\Layerdeck\bin`)
	for _, want := range []string{
		"Wait-Process -Id 4242 -Timeout 60",
		`$paths = @('C:\Users\O''Neil\AppData\Local\Layerdeck')`,
		`$_ -ne '%LOCALAPPDATA%\Layerdeck\bin' -and $_ -ne 'C:\Users\O''Neil\AppData\Local\Layerdeck\bin'`,
		"'DoNotExpandEnvironmentNames'", "'ExpandString'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the script lacks %q:\n%s", want, script)
		}
	}
	if strings.Contains(windowsFinalStep(0, nil, `C:\b`), "Wait-Process") {
		t.Errorf("the hand-run step waits for a process")
	}
	raw, err := base64.StdEncoding.DecodeString(encodePowerShell("é ok"))
	if err != nil || len(raw)%2 != 0 {
		t.Fatalf("%v, %d bytes", err, len(raw))
	}
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
	}
	if got := string(utf16.Decode(units)); got != "é ok" {
		t.Errorf("decoded %q", got)
	}
}

// uninstallHere points the client's folders and binary into a temp home
// with an install.sh install, with a fake service manager, no daemon and
// the terminal as given.
func uninstallHere(t *testing.T, terminal bool, answer string) uninstallIn {
	t.Helper()
	fakeServices(t, "linux")
	home, _ := os.UserHomeDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	// The folders as this system's client finds them: on macOS the state
	// is in ~/Library, on Windows both are in %LOCALAPPDATA%.
	in := uninstallIn{
		Home: home, Program: filepath.Join(home, "layerdeck", "layerdeck"),
		ConfigDir: config.Dir(), StateDir: state.Dir(),
	}
	in.ConfigFile = filepath.Join(in.ConfigDir, "config.v2.json")
	touch(t, in.Program)
	touch(t, in.ConfigFile)
	touch(t, filepath.Join(in.StateDir, "outbox", "a.json"))
	t.Cleanup(hint.SetProgram(in.Program))
	oldTerm, oldIn, oldDaemon, oldManaged := uninstallTerminal, uninstallInput, uninstallDaemon, uninstallManaged
	uninstallTerminal = func() bool { return terminal }
	uninstallInput = strings.NewReader(answer)
	uninstallDaemon = func(context.Context) bool { return false }
	uninstallManaged = func(string) string { return "" }
	t.Cleanup(func() {
		uninstallTerminal, uninstallInput, uninstallDaemon, uninstallManaged = oldTerm, oldIn, oldDaemon, oldManaged
	})
	return in
}

func TestUninstallDryRunListsEverythingAndRemovesNothing(t *testing.T) {
	in := uninstallHere(t, true, "")
	code, out, errOut := runOut(t, "uninstall", "--dry-run")
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	wants := []string{
		"layerdeck uninstall removes:\n",
		"  " + in.ConfigDir + "  (the config: the token and the printers' access codes)\n",
		"  " + filepath.Join(in.Home, "layerdeck") + "  (the install folder: ",
		"No background service is installed.\n",
		"It does not revoke this computer's token: revoke it on the website, https://",
		"/workshop/scripts\n",
		"--dry-run: nothing was removed\n",
	}
	if !within(runtime.GOOS, in.StateDir, in.ConfigDir) {
		wants = append(wants, "  "+in.StateDir+"  (the state: ")
	}
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	for _, p := range []string{in.Program, in.ConfigFile, in.StateDir} {
		if !exists(p) {
			t.Errorf("--dry-run removed %s", p)
		}
	}
}

func TestUninstallWithoutATerminalRefusesUnlessYes(t *testing.T) {
	in := uninstallHere(t, false, "")
	code, _, errOut := runOut(t, "uninstall")
	if code != 2 || !strings.Contains(errOut, "there is no terminal to ask in, so nothing was removed") ||
		!strings.Contains(errOut, in.Program+" uninstall --yes") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if !exists(in.Program) || !exists(in.ConfigDir) {
		t.Errorf("something was removed")
	}

	code, out, errOut := runOut(t, "uninstall", "--yes")
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d, stderr %q\n%s", code, errOut, out)
	}
	for _, p := range []string{filepath.Join(in.Home, "layerdeck"), in.ConfigDir, in.StateDir} {
		if exists(p) {
			t.Errorf("%s is still there", p)
		}
		if !within(runtime.GOOS, p, in.ConfigDir) || p == in.ConfigDir {
			if !strings.Contains(out, "removed "+p+"\n") {
				t.Errorf("stdout does not say %s was removed:\n%s", p, out)
			}
		}
	}
	// The folders around the client's are this system's: ~/.config and
	// ~/.local/state on Linux, ~/Library/Application Support on macOS,
	// %LOCALAPPDATA% on Windows, where there is no ~/.config at all.
	removed := []string{filepath.Join(in.Home, "layerdeck"), in.ConfigDir, in.StateDir}
	for _, p := range removed {
		around := filepath.Dir(p)
		if slices.ContainsFunc(removed, func(r string) bool { return within(runtime.GOOS, around, r) }) {
			continue // the state folder inside the config folder, on Windows
		}
		if !exists(around) {
			t.Errorf("%s, the folder around %s, was removed", around, p)
		}
	}
	if !exists(in.Home) {
		t.Errorf("the home folder %s was removed", in.Home)
	}
	if !strings.Contains(out, "this computer's token stays valid until you revoke it on the website: ") {
		t.Errorf("stdout %q", out)
	}
}

func TestUninstallAnsweredNoRemovesNothing(t *testing.T) {
	in := uninstallHere(t, true, "n\n")
	code, out, _ := runOut(t, "uninstall")
	if code != 1 || !strings.Contains(out, "Remove all of this? [y/N] ") || !strings.HasSuffix(out, "nothing was removed\n") {
		t.Errorf("exit %d, stdout %q", code, out)
	}
	if !exists(in.Program) || !exists(in.ConfigDir) || !exists(in.StateDir) {
		t.Errorf("something was removed")
	}
}

func TestUninstallStopsWhileADaemonStillRuns(t *testing.T) {
	in := uninstallHere(t, false, "")
	uninstallDaemon = func(context.Context) bool { return true }
	old := uninstallWait
	uninstallWait = 0
	t.Cleanup(func() { uninstallWait = old })
	code, _, errOut := runOut(t, "uninstall", "--yes")
	if code != 1 || !strings.Contains(errOut, "a Layerdeck daemon still runs") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if !exists(in.Program) || !exists(in.ConfigDir) {
		t.Errorf("something was removed")
	}
}

func TestUninstallIsACommandNotAGcodePath(t *testing.T) {
	if !known("uninstall") || slicerCall([]string{"uninstall", "--yes"}) {
		t.Errorf("uninstall is taken for a G-code path")
	}
	if code, _, errOut := runOut(t, "uninstall", "--purge"); code != 2 || !strings.Contains(errOut, `unknown argument "--purge"`) {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}
