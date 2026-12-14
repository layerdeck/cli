package hint

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestPOSIXQuotingIsShlexJoin(t *testing.T) {
	cases := map[string][]string{
		"/home/me/layerdeck/layerdeck link":           {"/home/me/layerdeck/layerdeck", "link"},
		"'/home/Jane Doe/layerdeck/layerdeck' outbox": {"/home/Jane Doe/layerdeck/layerdeck", "outbox"},
		`'/tmp/it'"'"'s/layerdeck'`:                   {"/tmp/it's/layerdeck"},
		"/x/layerdeck outbox clear --other-servers":   {"/x/layerdeck", "outbox", "clear", "--other-servers"},
		"/x/layerdeck ''":                             {"/x/layerdeck", ""},
		"a@b%c+d=e:f,g./h-i_j":                        {"a@b%c+d=e:f,g./h-i_j"},
	}
	for want, argv := range cases {
		if got := JoinPOSIX(argv); got != want {
			t.Errorf("JoinPOSIX(%q) = %q, want %q", argv, got, want)
		}
	}
}

func TestWindowsQuotingIsList2cmdline(t *testing.T) {
	cases := map[string][]string{
		`"C:\Users\Jane Doe\layerdeck\layerdeck.exe" link`: {`C:\Users\Jane Doe\layerdeck\layerdeck.exe`, "link"},
		`C:\layerdeck\layerdeck.exe ""`:                    {`C:\layerdeck\layerdeck.exe`, ""},
		`a\\\"b`:                                           {`a\"b`},
		`"a b\\"`:                                          {`a b\`},
	}
	for want, argv := range cases {
		if got := JoinWindows(argv); got != want {
			t.Errorf("JoinWindows(%q) = %q, want %q", argv, got, want)
		}
	}
}

func TestCommandNamesTheRealBinary(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(exe)
	if Program() != real {
		t.Errorf("Program() = %q, want %q", Program(), real)
	}
	restore := SetProgram(filepath.Join(t.TempDir(), "with space", "layerdeck"))
	defer restore()
	want := JoinPOSIX([]string{Program(), "link"})
	if runtime.GOOS == "windows" {
		want = JoinWindows([]string{Program(), "link"})
	}
	if got := Command("link"); got != want {
		t.Errorf("Command = %q, want %q", got, want)
	}
	if NotLinked() != "this computer is not linked yet. Link it with: "+want {
		t.Errorf("NotLinked = %q", NotLinked())
	}
	if RejectedToken() != "the server rejected this computer's token (revoked?). Relink with: "+want {
		t.Errorf("RejectedToken = %q", RejectedToken())
	}
	if Command() != JoinPOSIX([]string{Program()}) && Command() != JoinWindows([]string{Program()}) {
		t.Errorf("the hook line is %q", Command())
	}
}

func TestCommandCarriesTheConfigFileGivenOnTheCommandLine(t *testing.T) {
	defer SetProgram("/x/layerdeck")()
	if got, want := Command("link"), "/x/layerdeck link"; runtime.GOOS != "windows" && got != want {
		t.Errorf("no config: Command = %q, want %q", got, want)
	}
	abs := filepath.Join(t.TempDir(), "with space", "work.json")
	restore := SetConfig(abs)
	argv := []string{"/x/layerdeck", "--config", abs, "outbox", "clear", "--other-servers"}
	want := JoinPOSIX(argv)
	if runtime.GOOS == "windows" {
		want = JoinWindows(argv)
	}
	if got := Command("outbox", "clear", "--other-servers"); got != want {
		t.Errorf("Command = %q, want %q", got, want)
	}
	if got := Argv("outbox", "clear", "--other-servers"); !slices.Equal(got, argv) {
		t.Errorf("Argv = %q, want %q", got, argv)
	}
	if !strings.Contains(NotLinked(), "--config") || !strings.Contains(RejectedToken(), "--config") {
		t.Errorf("link hints lose the config: %q, %q", NotLinked(), RejectedToken())
	}
	restore()
	if strings.Contains(Command("link"), "--config") {
		t.Errorf("restore left the config in: %q", Command("link"))
	}
}
