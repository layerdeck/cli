package launch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/hint"
)

func TestRedactionMatchesThePythonReference(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", "redact.json"))
	if err != nil {
		t.Fatal("no redaction golden: run devbox run -- task parity:golden")
	}
	var cases []struct {
		Args     []string `json:"args"`
		Redacted []string `json:"redacted"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		// Appendix C: Go hides "[::1]:8080" (an address with a port), which
		// Python 1.6.12 keeps as it is. Every other value must match.
		want := append([]string(nil), c.Redacted...)
		for i, v := range want {
			if bracketPort.MatchString(v) {
				want[i] = Redacted
			}
		}
		if got := RedactArgs(c.Args); !reflect.DeepEqual(got, want) {
			t.Errorf("RedactArgs(%q) = %q; Python %q", c.Args, got, c.Redacted)
		}
	}
}

func TestNoSecretSurvivesInTheCommand(t *testing.T) {
	defer hint.SetProgram("/home/me/layerdeck/layerdeck")()
	argv := []string{"/home/me/layerdeck/layerdeck", "ams", "--access-code", "SECRET1", "--printer-ip", "192.168.1.50", "--token=SECRET2"}
	command := Command(argv)
	for _, secret := range []string{"SECRET1", "SECRET2", "192.168.1.50", "/home/me"} {
		if strings.Contains(command, secret) {
			t.Errorf("%q leaks %q", command, secret)
		}
	}
}

func TestTheProgramNamesItselfWithoutItsFolder(t *testing.T) {
	defer hint.SetProgram("/home/me/layerdeck/layerdeck")()
	got := Command([]string{"/home/me/layerdeck/layerdeck", "listen", "--server", "https://u:p@api.example/v1"})
	if got != "layerdeck listen --server https://api.example" {
		t.Errorf("Command = %q", got)
	}
}

func TestAMalformedURLIsHiddenWhole(t *testing.T) {
	// Python 1.6.12's urlsplit raises ValueError on these, so launch_command
	// fails there; Go hides the whole value (Appendix C).
	for _, value := range []string{
		"http://u:SENTINEL@host:badport/x",
		"https://u:SENTINEL@[bad/x",
		"HTTPS://u:SENTINEL@exa mple.com/x",
	} {
		got := RedactArgs([]string{"listen", value, "--server=" + value})
		want := []string{"listen", Redacted, "--server=" + Redacted}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("RedactArgs(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestABracketedAddressWithAPortIsHidden(t *testing.T) {
	// Python 1.6.12 keeps "[::1]:8080" as it is (Appendix C).
	for _, value := range []string{"[::1]:8080", "[fe80::1]:80", "[::1]", "::1", "192.168.1.50:8080"} {
		if got := plainValue(value); got != Redacted {
			t.Errorf("plainValue(%q) = %q, want %q", value, got, Redacted)
		}
	}
}

func TestTheCommandIsPrintableAndCapped(t *testing.T) {
	defer hint.SetProgram("/x/layerdeck")()
	got := Command([]string{"/x/layerdeck", "ams", "--serial", strings.Repeat("Ä", 400)})
	if len(got) > CommandMax || !regexp.MustCompile(`^[\x20-\x7e]*$`).MatchString(got) || !strings.HasSuffix(got, "...") {
		t.Errorf("Command = %q (%d)", got, len(got))
	}
}

func TestServiceTerminalOrBackground(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	cases := []struct {
		vars map[string]string
		tty  bool
		want string
	}{
		{map[string]string{"LAYERDECK_SERVICE": "1"}, true, "service"},
		{map[string]string{"XPC_SERVICE_NAME": "app.layerdeck.layerdeck"}, false, "service"},
		{map[string]string{"INVOCATION_ID": "abc"}, false, "service"}, // a systemd unit written before 1.6.6
		{map[string]string{"INVOCATION_ID": "abc"}, true, "terminal"}, // a terminal opened from systemd-run
		{map[string]string{"XPC_SERVICE_NAME": "0"}, true, "terminal"},
		{map[string]string{}, false, "background"},
	}
	for _, c := range cases {
		if got := Runner(env(c.vars), c.tty); got != c.want {
			t.Errorf("Runner(%v, %v) = %q, want %q", c.vars, c.tty, got, c.want)
		}
	}
}

func TestCurrentCarriesThePIDAndStartTime(t *testing.T) {
	info := Current()
	if info.PID != os.Getpid() || !regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`).MatchString(info.StartedAt) {
		t.Errorf("info %+v", info)
	}
	if info.Runner != "background" && info.Runner != "terminal" {
		t.Errorf("runner %q", info.Runner)
	}
}

func TestWhatPythonHidesGoHidesToo(t *testing.T) {
	// Each want is what redact_args of Python 1.6.12 gives (run from the
	// reference at c31ea63): Python's $ matches before a trailing newline,
	// its \d matches any Unicode digit, and urlsplit strips leading control
	// characters and spaces and removes tabs and newlines inside the scheme.
	cases := []struct{ value, want string }{
		{"192.168.1.50\n", Redacted},
		{"192.168.1.50:8080\n", Redacted},
		{"::1\n", Redacted},
		{"[::1]\n", Redacted},
		{"[::1]:8080\n", Redacted},
		{"１９２.１６８.１.５０", Redacted},
		{"١٢٣.1.1.1", Redacted},
		{" https://u:p@host", "https://host"},
		{"\thttps://u:p@host", "https://host"},
		{"\x01https://u:p@host/x", "https://host"},
		{"\nhttps://u:p@host:99", "https://host:99"},
		{"ht\ntps://u:p@h", "https://h"},
		{"h\ttt\rps://u:p@host", "https://host"},
		{"https://u:p@host\n", "https://host"},
		{"HTTP://u:p@Host:80/a/b", "http://host:80"},
		{"1.2.3.4\n\n", "1.2.3.4\n\n"}, // one newline only: Python keeps it too
	}
	for _, c := range cases {
		if got := RedactArgs([]string{c.value})[0]; got != c.want {
			t.Errorf("RedactArgs(%q) = %q, want %q", c.value, got, c.want)
		}
	}
	flags := []struct{ args, want []string }{
		{[]string{"--ip\n", "1.1.1"}, []string{"--ip\n", Redacted}},
		{[]string{"--printer-ip\n=x"}, []string{"--printer-ip\n=" + Redacted}},
	}
	for _, c := range flags {
		if got := RedactArgs(c.args); !reflect.DeepEqual(got, c.want) {
			t.Errorf("RedactArgs(%q) = %q, want %q", c.args, got, c.want)
		}
	}
}
