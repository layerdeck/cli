package main

import (
	"bytes"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/hint"
)

// configSetup is a config of the test's own with cfg in it.
func configSetup(t *testing.T, cfg config.Config) string {
	t.Helper()
	path, _ := isolate(t)
	t.Cleanup(config.SetPath(path))
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	return path
}

func runOut(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestConfigGetListsEverySettingWithoutASecret(t *testing.T) {
	configSetup(t, config.Config{Token: "tok-SECRET", Printers: []config.Printer{
		{Serial: "01P00A1", IP: "192.168.1.50", AccessCode: "52918374", CertSHA256: "abcd"}}})
	code, out, errOut := runOut(t, "config", "get")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	for _, want := range []string{"server = https://api.layerdeck.net\n", "site = https://www.layerdeck.net\n", "auto_update = false\n",
		"update_channel = ", "ams_preview = true\n", "crash_reports = true\n", "token = set\n", "printers.01P00A1.ip = 192.168.1.50\n",
		"printers.01P00A1.access_code = set\n", "printers.01P00A1.cert_sha256 = abcd\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "tok-SECRET") || strings.Contains(out, "52918374") {
		t.Errorf("a secret is shown:\n%s", out)
	}
	if code, out, _ := runOut(t, "config", "get", "printers.01P00A1.ip"); code != 0 || out != "192.168.1.50\n" {
		t.Errorf("exit %d, %q", code, out)
	}
	if code, _, errOut := runOut(t, "config", "get", "colour"); code != 1 || !strings.Contains(errOut, `there is no setting "colour"`) {
		t.Errorf("exit %d, %q", code, errOut)
	}
}

func TestConfigSetChangesOneSettingAndTellsTheDaemon(t *testing.T) {
	configSetup(t, config.Config{Printers: []config.Printer{{Serial: "01P00A1"}}})
	fake := controltest.Start(t)
	for _, c := range []struct{ key, value, shown string }{
		{"auto_update", "true", "true"},
		{"update_channel", "stable", "stable"},
		{"ams_preview", "false", "false"},
		{"crash_reports", "false", "false"},
		{"site", "https://WEB.example/", "https://web.example"},
		{"printers.01P00A1.ip", "192.168.1.60", "192.168.1.60"},
		{"printers.01P00A1.access_code_file", "~/secrets/printer", "~/secrets/printer"},
	} {
		code, out, errOut := runOut(t, "config", "set", c.key, c.value)
		if code != 0 || out != c.key+" = "+c.shown+"\n" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", c.key, code, out, errOut)
		}
	}
	cfg, err := config.Load()
	if err != nil || cfg.AutoUpdate == nil || !*cfg.AutoUpdate || cfg.UpdateChannel != "stable" || cfg.AMSPreview == nil || *cfg.AMSPreview || cfg.CrashReports == nil || *cfg.CrashReports || cfg.CrashReportsOn() ||
		cfg.Site != "https://web.example" || cfg.Printers[0].IP != "192.168.1.60" || cfg.Printers[0].AccessCodeFile != "~/secrets/printer" {
		t.Errorf("saved %+v %v", cfg, err)
	}
	if fake.Reloads() != 7 {
		t.Errorf("%d reloads, want 7", fake.Reloads())
	}
	// "" goes back to the default.
	if code, out, _ := runOut(t, "config", "set", "auto_update", ""); code != 0 || out != "auto_update = false\n" {
		t.Errorf("exit %d, %q", code, out)
	}
	if code, out, _ := runOut(t, "config", "set", "crash_reports", ""); code != 0 || out != "crash_reports = true\n" {
		t.Errorf("exit %d, %q", code, out)
	}
}

func TestConfigSetRefusesBadValues(t *testing.T) {
	configSetup(t, config.Config{Printers: []config.Printer{{Serial: "01P00A1"}}})
	for _, c := range []struct{ key, value, want string }{
		{"auto_update", "yes", `must be true or false, not "yes"`},
		{"update_channel", "nightly", `there is no "nightly" channel`},
		{"site", "http://web.example", "web.example"},
		{"printers.01P00A9.ip", "192.168.1.60", "the config has no printer 01P00A9"},
		{"printers.01P00A1.ip", "http://x/y", "is not a printer address"},
		{"printers.01P00A1.cert_sha256", "abcd", "ams --trust-new-cert"},
		{"colour", "red", `there is no setting "colour"`},
	} {
		code, _, errOut := runOut(t, "config", "set", c.key, c.value)
		if code != 1 || !strings.Contains(errOut, c.want) {
			t.Errorf("%s %s: exit %d, stderr %q", c.key, c.value, code, errOut)
		}
	}
	if cfg, _ := config.Load(); cfg.AutoUpdate != nil || cfg.UpdateChannel != "" || cfg.Site != "" || cfg.Printers[0].IP != "" {
		t.Errorf("a refused value was saved: %+v", cfg)
	}
}

// A secret on the command line is refused, and never echoed.
func TestConfigSetRefusesASecret(t *testing.T) {
	configSetup(t, config.Config{Printers: []config.Printer{{Serial: "01P00A1"}}})
	for _, c := range []struct{ key, want string }{
		{"token", hint.Command("link")},
		{"printers.01P00A1.access_code", hint.Command("config", "set", "printers.01P00A1.access_code_file", "PATH")},
	} {
		code, out, errOut := runOut(t, "config", "set", c.key, "s3cr3t-value")
		if code != 1 || !strings.Contains(errOut, "is a secret and is never given on the command line") || !strings.Contains(errOut, c.want) {
			t.Errorf("%s: exit %d, stderr %q", c.key, code, errOut)
		}
		if strings.Contains(out+errOut, "s3cr3t-value") {
			t.Errorf("%s: the secret is echoed", c.key)
		}
	}
	if cfg, _ := config.Load(); cfg.Token != "" || cfg.Printers[0].AccessCode != "" {
		t.Errorf("a secret was saved")
	}
}

func TestConfigSetOnAReadOnlyConfigShowsTheLineToAdd(t *testing.T) {
	path := configSetup(t, config.Config{Printers: []config.Printer{{Serial: "01P00A1"}}})
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && os.Getuid() == 0 {
		t.Skip("root writes a read-only file")
	}
	code, _, errOut := runOut(t, "config", "set", "auto_update", "true")
	if code != 1 || !strings.Contains(errOut, "is read-only") || !strings.Contains(errOut, `Put this line in it: "auto_update": true`) {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	code, _, errOut = runOut(t, "config", "set", "printers.01P00A1.ip", "192.168.1.60")
	if code != 1 || !strings.Contains(errOut, `Put this line in the entry of "01P00A1" under "printers": "ip": "192.168.1.60"`) {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// A new server drops the old one's token, as print --server does.
func TestConfigSetServerSwitchesServers(t *testing.T) {
	configSetup(t, config.Config{Server: "https://api.one.example", Token: "tok-one"})
	code, out, errOut := runOut(t, "config", "set", "server", "https://API.two.example/")
	if code != 0 || out != "server = https://api.two.example\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	cfg, err := config.Load()
	if err != nil || cfg.Server != "https://api.two.example" || cfg.Token != "" {
		t.Errorf("saved %+v %v", cfg, err)
	}
	if code, _, errOut := runOut(t, "config", "set", "server", "http://api.two.example"); code != 1 || !strings.Contains(errOut, "layerdeck config set server: ") || !strings.Contains(errOut, "Nothing was changed") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}
