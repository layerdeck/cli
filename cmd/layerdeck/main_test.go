package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/screen"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/version"
)

func TestVersionPrintsTheBuildVersion(t *testing.T) {
	for _, name := range []string{"version", "--version"} {
		var out, errOut bytes.Buffer
		if code := run([]string{name}, &out, &errOut); code != 0 {
			t.Fatalf("%s: exit %d, stderr %q", name, code, errOut.String())
		}
		if out.String() != version.Version+"\n" {
			t.Fatalf("%s: stdout %q, want %q", name, out.String(), version.Version+"\n")
		}
	}
}

func TestVersionDashVAddsTheCommitAndDate(t *testing.T) {
	for _, name := range []string{"version", "--version"} {
		var out, errOut bytes.Buffer
		if code := run([]string{name, "-v"}, &out, &errOut); code != 0 {
			t.Fatalf("%s -v: exit %d", name, code)
		}
		commit, date := version.Build()
		want := version.Version + " (commit " + commit + ", " + date + ")\n"
		if out.String() != want {
			t.Errorf("%s -v: stdout %q, want %q", name, out.String(), want)
		}
	}
}

func TestHelpListsTheCommands(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		var out, errOut bytes.Buffer
		if code := run([]string{arg}, &out, &errOut); code != 0 {
			t.Fatalf("%s: exit %d", arg, code)
		}
		for _, want := range []string{"layerdeck PATH.gcode", "layerdeck link", "layerdeck run", "layerdeck status", "layerdeck doctor", "layerdeck listen", "layerdeck outbox", "layerdeck printers", "layerdeck service install", "layerdeck version", "--config FILE"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: help lacks %q", arg, want)
			}
		}
	}
}

func TestLaterPhaseCommandsSayTheyAreNotHereYet(t *testing.T) {
	for cmd := range later {
		var out, errOut bytes.Buffer
		if code := run([]string{cmd}, &out, &errOut); code != 2 {
			t.Errorf("%s: exit %d, want 2", cmd, code)
		}
		if !strings.Contains(errOut.String(), "layerdeck "+cmd+" is not in this pre-release yet") {
			t.Errorf("%s: stderr %q", cmd, errOut.String())
		}
		if python[cmd] != strings.Contains(errOut.String(), "layerdeck.pyz still does it") {
			t.Errorf("%s: stderr %q", cmd, errOut.String())
		}
	}
}

// layerdeck printers reads the --config file and listens; here on a port
// of its own, never UDP 2021, where nothing announces itself.
func TestPrintersListsTheConfiguredPrinters(t *testing.T) {
	cfg, _ := isolate(t)
	restore := config.SetPath(cfg)
	err := config.Save(config.Config{Server: "https://this.example", Printers: []config.Printer{
		{Serial: "01P00A391800123", Name: "Bench", IP: "192.168.1.50", AccessCode: "CODE-55120", CertSHA256: "abcdef0123456789"},
	}})
	restore()
	if err != nil {
		t.Fatal(err)
	}
	old := discover
	discover = (&bambu.Driver{DiscoveryPort: "0"}).Discover
	t.Cleanup(func() { discover = old })
	var out, errOut bytes.Buffer
	if code := run([]string{"--config", cfg, "printers", "--seconds", "1"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	for _, want := range []string{"01P00A391800123 (in the config, NOT HEARD)", "name:           Bench", "mode:           not heard", "access code:    set"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout lacks %q: %q", want, out.String())
		}
	}
	if !strings.Contains(errOut.String(), "listening for printer announcements for 1 s") || !strings.Contains(errOut.String(), "UDP 2021") {
		t.Errorf("stderr %q", errOut.String())
	}
	if strings.Contains(out.String()+errOut.String(), "CODE-55120") || strings.Contains(out.String()+errOut.String(), "abcdef0123456789") {
		t.Error("a secret was printed")
	}
}

func gcodeFixture() string { return filepath.Join("..", "..", "testdata", "bambu_studio_tail.gcode") }

// isolate gives the test its own log and config file, and returns both.
func isolate(t *testing.T) (cfg, log string) {
	t.Helper()
	log = filepath.Join(t.TempDir(), "log.txt")
	t.Setenv("LAYERDECK_LOG", log)
	return filepath.Join(t.TempDir(), "config.v2.json"), log
}

// With no terminal, no command prints the overview, as status does, and
// succeeds whatever it says: a slicer line that lost its path still never
// fails the slice.
func TestNoCommandWithoutATerminalPrintsTheOverviewAndSucceeds(t *testing.T) {
	cfg, _ := isolate(t)
	for _, args := range [][]string{nil, {"--config", cfg}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 0 || errOut.String() != "" {
			t.Errorf("%q: exit %d, stderr %q", args, code, errOut.String())
		}
		for _, want := range []string{"Daemon    not running", "Outbox    0 waiting", "Problems"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%q: missing %q in\n%s", args, want, out.String())
			}
		}
	}
}

// In a terminal, no command opens the status screen, with colour unless
// NO_COLOR says otherwise.
func TestNoCommandInATerminalOpensTheScreen(t *testing.T) {
	isolate(t)
	oldI, oldS := interactive, showScreen
	t.Cleanup(func() { interactive, showScreen = oldI, oldS })
	interactive = func(io.Writer) bool { return true }
	var got screen.Deps
	opened := 0
	showScreen = func(d screen.Deps, color bool) error {
		got, opened = d, opened+1
		return nil
	}
	var out, errOut bytes.Buffer
	if code := run(nil, &out, &errOut); code != 0 || opened != 1 || out.Len() != 0 {
		t.Fatalf("exit %d, opened %d, stdout %q", code, opened, out.String())
	}
	if st := got.Status(context.Background()); st.Daemon != control.NotRunning {
		t.Errorf("the screen's status: %+v", st)
	}
	if got.Command("status") != hint.Command("status") || got.Version != version.Version {
		t.Errorf("deps %q %q", got.Command("status"), got.Version)
	}
	showScreen = func(screen.Deps, bool) error { return errors.New("no tty") }
	errOut.Reset()
	if code := run(nil, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "the status screen stopped (no tty); see the same report with:") {
		t.Errorf("a failed screen: exit %d, stderr %q", code, errOut.String())
	}
}

func TestUnlinkIsKnownButNotHereYet(t *testing.T) {
	isolate(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"unlink"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "layerdeck unlink is not in this pre-release yet") {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
}

func TestAPathAloneRunsTheHookAsTheSlicerCallsIt(t *testing.T) {
	cfg, _ := isolate(t)
	for _, args := range [][]string{
		{gcodeFixture(), "--dry-run"},
		{"print", gcodeFixture(), "--dry-run"},
		{"--config", cfg, gcodeFixture(), "--dry-run"},
		{"--dry-run", gcodeFixture()},
	} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 0 || !strings.Contains(out.String(), `"source": "script"`) {
			t.Errorf("%q: exit %d, stdout %.60q", args, code, out.String())
		}
	}
}

func TestAGCodeRunExitsZeroWhateverHappens(t *testing.T) {
	cfg, log := isolate(t)
	for _, args := range [][]string{
		{gcodeFixture(), "--bogus"}, {gcodeFixture(), "--config"}, {"/nonexistent/x.gcode"},
		{"--config", cfg, gcodeFixture(), "--config"}, {"--config", cfg, "print", gcodeFixture(), "--config"},
	} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 0 {
			t.Errorf("%q: exit %d", args, code)
		}
	}
	if raw, _ := os.ReadFile(log); !strings.Contains(string(raw), "--config needs a file") {
		t.Errorf("the broken --config was not logged: %q", raw)
	}
}

func TestUsageErrorsWithoutAGCodePathExitTwo(t *testing.T) {
	cfg, log := isolate(t)
	for _, args := range [][]string{
		{"--config"}, {"outbox", "--config"}, {"link", "--config"}, {"--unknown", "foo"}, {"print", "--unknown", "foo"},
		// A valid --config pair before the command, a bad one after it:
		// the command is still the command, never a G-code path.
		{"--config", cfg, "outbox", "--config"}, {"--config=" + cfg, "outbox", "--config"},
		{"--config", cfg, "link", "--config"}, {"--config", cfg, "listen", "--config"},
		{"--config", cfg, "version", "--config"}, {"--config", cfg, "print", "--config"},
		{"--config", cfg, "--config"}, {"--config", cfg, "verify", "--config"},
		{"printers", "--seconds", "0"}, {"--config", cfg, "printers", "--bogus"}, {"printers", "x.gcode"},
	} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 {
			t.Errorf("%q: exit %d, want 2 (stderr %q)", args, code, errOut.String())
		}
	}
	if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "this slice is not recorded") {
		t.Errorf("a usage error was logged as a slicer call: %q", raw)
	}
}

// A command name is never a G-code path, though printhook.PathGiven takes any
// bare word for one: link, listen, outbox, print and the rest never reach the
// slicer path, so their usage errors exit 2 and nothing is logged as a slice.
func TestAKnownCommandIsNeverAGCodePath(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"link"}, false}, {[]string{"listen"}, false}, {[]string{"outbox"}, false},
		{[]string{"outbox", "x.gcode"}, false}, {[]string{"print"}, false}, {[]string{"version"}, false}, {[]string{"--version"}, false},
		{[]string{"help"}, false}, {[]string{"verify"}, false}, {[]string{"link", "--bogus"}, false},
		{[]string{"printers"}, false}, {[]string{"printers", "x.gcode"}, false}, {[]string{"service"}, false},
		{[]string{"print", "x.gcode"}, true}, {[]string{"x.gcode"}, true}, {[]string{"--dry-run", "x.gcode"}, true},
		{[]string{"--unknown", "foo"}, false}, {nil, false},
	} {
		if got := slicerCall(c.args); got != c.want {
			t.Errorf("slicerCall(%q) = %v, want %v", c.args, got, c.want)
		}
	}
	cfg, log := isolate(t)
	// Neither runs the browser or the network: the option is bad, so the
	// command stops at its arguments. As a path, "link" would exit 0 here.
	for _, args := range [][]string{{"link", "--bogus"}, {"listen", "--bogus"}, {"--config", cfg, "link", "--bogus"}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 {
			t.Errorf("%q: exit %d, want 2 (stderr %q)", args, code, errOut.String())
		}
	}
	if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "this slice is not recorded") {
		t.Errorf("a command was logged as a slicer call: %q", raw)
	}
}

func TestTakeConfigKeepsTheCommandOnAnError(t *testing.T) {
	for _, c := range []struct {
		args, rest []string
		path       string
		fails      bool
	}{
		{[]string{"--config", "a", "outbox"}, []string{"outbox"}, "a", false},
		{[]string{"outbox", "--config=a", "flush"}, []string{"outbox", "flush"}, "a", false},
		{[]string{"--config", "a", "--", "--config", "b"}, []string{"--", "--config", "b"}, "a", false},
		{[]string{"--config", "a", "outbox", "--config"}, []string{"outbox", "--config"}, "", true},
		{[]string{"--config=a", "x.gcode", "--config"}, []string{"x.gcode", "--config"}, "", true},
		{[]string{"--config"}, []string{"--config"}, "", true},
		// An empty value, or an option where the file should be, is no file:
		// the bad words go, the rest stays, so the command is still worked out.
		{[]string{"--config", "", "outbox", "clear"}, []string{"outbox", "clear"}, "", true},
		{[]string{"--config=", "outbox", "flush"}, []string{"outbox", "flush"}, "", true},
		{[]string{"--config", "--dry-run", "f.gcode"}, []string{"f.gcode"}, "", true},
		{[]string{"--config", "-x", "outbox", "clear"}, []string{"outbox", "clear"}, "", true},
		{[]string{"--config=--dry-run", "f.gcode"}, []string{"f.gcode"}, "", true},
		{[]string{"--config", "a", "--config", "", "outbox"}, []string{"outbox"}, "", true},
	} {
		rest, path, err := takeConfig(c.args)
		if (err != nil) != c.fails || path != c.path || strings.Join(rest, "\x00") != strings.Join(c.rest, "\x00") {
			t.Errorf("takeConfig(%q) = %q, %q, %v", c.args, rest, path, err)
		}
	}
}

// "--config" with no file must not mean the default config: that would flush
// or clear a queue the person did not name.
func TestAnEmptyConfigValueIsAUsageError(t *testing.T) {
	_, log := isolate(t)
	store := outbox.New(state.OutboxDir(), nil)
	item, err := store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, "https://other.example", "k", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(item) })
	for _, args := range [][]string{
		{"--config", "", "outbox", "clear", "--other-servers"}, {"--config=", "outbox", "flush"},
		{"outbox", "clear", "--other-servers", "--config="},
		{"--config", "-x", "outbox", "clear", "--other-servers"},
	} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "--config needs a file") {
			t.Errorf("%q: exit %d, want 2 (stderr %q)", args, code, errOut.String())
		}
		if _, err := os.Stat(item); err != nil {
			t.Fatalf("%q deleted the item: %v", args, err)
		}
	}
	// The slicer's line with a lost file: logged, exit 0, nothing sent or saved.
	var out, errOut bytes.Buffer
	if code := run([]string{"--config", "--dry-run", gcodeFixture()}, &out, &errOut); code != 0 {
		t.Errorf("slicer call: exit %d", code)
	}
	if out.Len() != 0 {
		t.Errorf("the slice was processed: %.80q", out.String())
	}
	if raw, _ := os.ReadFile(log); !strings.Contains(string(raw), "--config needs a file") {
		t.Errorf("the usage error was not logged: %q", raw)
	}
	if files := store.Files(); len(files) != 1 || files[0] != item {
		t.Errorf("the slice was saved: %q", files)
	}
}

func TestTheConfigFlagChoosesTheFile(t *testing.T) {
	cfg, _ := isolate(t)
	var out, errOut bytes.Buffer
	// --flush, not --dry-run: a dry run saves nothing, --server included.
	run([]string{"print", gcodeFixture(), "--flush", "--server", "http://localhost:9", "--config=" + cfg}, &out, &errOut)
	if raw, err := os.ReadFile(cfg); err != nil || !strings.Contains(string(raw), "http://localhost:9") {
		t.Errorf("config %q, %v", raw, err)
	}
}

func TestOutboxSaysNothingWaits(t *testing.T) {
	cfg, _ := isolate(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"outbox", "--config", cfg}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "nothing waiting to send") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
}

// A config that cannot be read (here valid JSON with a wrongly typed
// field) must not flush to the default server or clear the wrong items:
// the config and the queue keep every byte.
func TestABrokenConfigStopsOutboxFlushAndClear(t *testing.T) {
	cfg, _ := isolate(t)
	broken := []byte(`{"version":2,"server":"https://old.example","printers":"invalid"}`)
	if err := os.WriteFile(cfg, broken, 0o600); err != nil {
		t.Fatal(err)
	}
	store := outbox.New(state.OutboxDir(), nil)
	item, err := store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, "https://other.example", "k", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(item) })
	before, _ := os.ReadFile(item)
	// A refused item: `clear --rejected` is the one that would delete it.
	refused := filepath.Join(filepath.Dir(item), "rejected", "refused.json")
	if err := os.MkdirAll(filepath.Dir(refused), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(refused, []byte(`{"kind":"print"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(refused) })
	refusedBefore, _ := os.ReadFile(refused)
	for _, args := range [][]string{{"clear", "--other-servers"}, {"clear", "--rejected"}, {"flush"}} {
		var out, errOut bytes.Buffer
		code := run(append([]string{"outbox", "--config", cfg}, args...), &out, &errOut)
		if code != 1 || !strings.Contains(errOut.String(), "nothing was sent or deleted") {
			t.Errorf("%q: exit %d, stderr %q", args, code, errOut.String())
		}
		if after, _ := os.ReadFile(cfg); !bytes.Equal(broken, after) {
			t.Errorf("%q rewrote the config", args)
		}
		if after, err := os.ReadFile(item); err != nil || !bytes.Equal(before, after) {
			t.Errorf("%q changed the queue: %v", args, err)
		}
		if after, err := os.ReadFile(refused); err != nil || !bytes.Equal(refusedBefore, after) {
			t.Errorf("%q changed rejected/: %v", args, err)
		}
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"outbox", "--config", cfg}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "(for https://other.example)") {
		t.Errorf("the listing: exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
}

// A command printed in a message must act on the config it was printed for:
// following "outbox clear --other-servers" without --config would delete the
// default config's items, or the work config's own.
func TestPrintedCommandsCarryTheConfigGivenOnTheCommandLine(t *testing.T) {
	cfg, log := isolate(t)
	restore := config.SetPath(cfg)
	err := config.Save(config.Config{Server: "https://this.example", Token: "tok"})
	restore()
	if err != nil {
		t.Fatal(err)
	}
	store := outbox.New(state.OutboxDir(), nil)
	item, err := store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, "https://other.example", "k", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(item) })
	// The person typed a relative path. Run from the config's folder: on
	// Windows the temp folder and the checkout can be on different drives,
	// where no relative path joins them.
	t.Chdir(filepath.Dir(cfg))
	rel := filepath.Base(cfg)
	var out, errOut bytes.Buffer
	run([]string{"--config", rel, "outbox", "flush"}, &out, &errOut)
	raw, _ := os.ReadFile(log)
	var line string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.Contains(l, "clear --other-servers") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no clear --other-servers hint in the log: %q (stdout %q)", raw, out.String())
	}
	for _, want := range []string{"--config", cfg, "outbox clear --other-servers"} {
		if !strings.Contains(line, want) {
			t.Errorf("the hint lacks %q: %q", want, line)
		}
	}
	// The hint is set for one run only.
	if got := hint.Command("link"); strings.Contains(got, "--config") {
		t.Errorf("the config leaked out of run: %q", got)
	}
}

// TestHelperMain is not a test: TestTheHookRunsFromAFolderWithSpaces runs a
// copy of this test binary with LD_MAIN set and the hook's arguments after
// "--".
func TestHelperMain(t *testing.T) {
	if os.Getenv("LD_MAIN") == "" {
		t.Skip("helper process only")
	}
	t.Setenv("LAYERDECK_LOG", os.Getenv("LD_MAIN_LOG"))
	os.Exit(run(flag.Args(), os.Stdout, os.Stderr))
}

func copyFile(t *testing.T, from, to string, mode os.FileMode) {
	t.Helper()
	raw, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, raw, mode); err != nil {
		t.Fatal(err)
	}
}

// The hook is set up in slicers by path, and on Windows that path often
// holds spaces ("C:\Users\Jane Doe\..."): run it from such a folder, on a
// G-code file in another.
func TestTheHookRunsFromAFolderWithSpaces(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "Layerdeck client")
	slices := filepath.Join(t.TempDir(), "my slices")
	for _, dir := range []string{bin, slices} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(bin, "layerdeck hook")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	copyFile(t, os.Args[0], exe, 0o700)
	slice := filepath.Join(slices, "plate one.gcode")
	copyFile(t, gcodeFixture(), slice, 0o600)

	l, err := net.Listen("tcp", "127.0.0.1:0") // a server that is down
	if err != nil {
		t.Fatal(err)
	}
	down := "http://" + l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(bin, "config v2.json")
	restore := config.SetPath(cfgPath)
	err = config.Save(config.Config{Server: down, Token: "tok"})
	restore()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(bin, "layerdeck print.log")

	hook := func(args ...string) (string, error) {
		cmd := exec.Command(exe, append([]string{"-test.run=^TestHelperMain$", "--", "--config", cfgPath}, args...)...)
		cmd.Env = append(os.Environ(), "LD_MAIN=1", "LD_MAIN_LOG="+log)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, io.Discard
		err := cmd.Run()
		return out.String(), err
	}
	if out, err := hook(slice, "--dry-run"); err != nil || !strings.Contains(out, `"source": "script"`) {
		t.Errorf("dry run: %v, stdout %.80q", err, out)
	}
	if _, err := hook(slice); err != nil {
		t.Errorf("the slicer's call: %v", err)
	}
	raw, _ := os.ReadFile(log)
	if !strings.Contains(string(raw), "saved print") || !strings.Contains(string(raw), "to send later") {
		t.Errorf("log %q", raw)
	}
}
