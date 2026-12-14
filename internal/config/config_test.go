package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/logx"
)

func useTempPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub", FileName)
	t.Cleanup(SetPath(path))
	return path
}

func mustLoad(t *testing.T) Config {
	t.Helper()
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// chmodReadOnly makes path read-only on every OS: on Windows os.Chmod
// without the owner write bit sets the read-only attribute.
func chmodReadOnly(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
}

func TestPathsFollowTheEnvironmentAndTheFlag(t *testing.T) {
	var want string
	if runtime.GOOS == "windows" {
		want = filepath.Join(os.Getenv("LOCALAPPDATA"), "Layerdeck", FileName)
	} else {
		want = filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "layerdeck", FileName)
	}
	if Path() != want {
		t.Errorf("Path() = %q, want %q", Path(), want)
	}
	restore := SetPath(filepath.FromSlash("/etc/layerdeck/x.json"))
	if Path() != filepath.FromSlash("/etc/layerdeck/x.json") {
		t.Errorf("--config: Path() = %q", Path())
	}
	restore()
	t.Setenv("LAYERDECK_CONFIG", filepath.FromSlash("/x/c.json"))
	if PythonPath() != filepath.FromSlash("/x/c.json") {
		t.Errorf("PythonPath() = %q", PythonPath())
	}
	t.Setenv("LAYERDECK_CONFIG", "")
	if want := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "layerdeck", "config.json"); PythonPath() != want {
		t.Errorf("PythonPath() = %q, want %q", PythonPath(), want)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	home, _ := os.UserHomeDir()
	if want := filepath.Join(home, ".config", "layerdeck", "config.json"); PythonPath() != want {
		t.Errorf("PythonPath() = %q, want %q", PythonPath(), want)
	}
}

func TestNoConfigAtAllIsAnEmptyOne(t *testing.T) {
	useTempPath(t)
	t.Setenv("LAYERDECK_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	c, err := Load()
	if err != nil || c.Version != Version || c.Token != "" || c.ServerOrDefault() != DefaultServer {
		t.Errorf("Load = %+v, %v", c, err)
	}
}

func TestTheFirstRunImportsThePythonConfigAndNeverTouchesIt(t *testing.T) {
	path := useTempPath(t)
	src, err := os.ReadFile(filepath.Join("..", "..", "testdata", "python", "config.json"))
	if err != nil {
		t.Fatal("no Python config fixture: run devbox run -- task parity:golden")
	}
	py := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(py, src, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAYERDECK_CONFIG", py)
	before, _ := os.Stat(py)

	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "mat_test_token" || c.Server != "https://api.layerdeck.net" || c.Site != "https://www.layerdeck.net" ||
		c.PendingLink == nil || c.PendingLink.Code != "ABCD2345" || c.AutoUpdate == nil || !*c.AutoUpdate ||
		c.AMSPreview == nil || *c.AMSPreview || c.ImportedFrom != py {
		t.Errorf("imported %+v", c)
	}
	if len(c.Printers) != 1 {
		t.Fatalf("printers %+v", c.Printers)
	}
	p := c.Printers[0]
	if p.Serial != "01P00A391800123" || p.PrinterID != "4f0c7a52" || p.IP != "192.168.1.50" || p.AccessCode != "12345678" ||
		p.AMSModel != "AMS 2 Pro" || len(p.CertSHA256) != 64 || len(p.FTPSCertSHA256) != 64 || string(p.Extra["note"]) == "" {
		t.Errorf("printer %+v", p)
	}
	var future struct {
		Kept bool `json:"kept"`
	}
	if err := json.Unmarshal(c.Extra["future_key"], &future); err != nil || !future.Kept {
		t.Errorf("an unknown key was not kept: %s", c.Extra["future_key"])
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the import was not saved: %v", err)
	}
	after, _ := os.Stat(py)
	if raw, _ := os.ReadFile(py); !bytes.Equal(raw, src) || !after.ModTime().Equal(before.ModTime()) {
		t.Error("the Python config was changed")
	}
	// Once imported, config.v2.json is the config: a later Python change
	// is not imported again.
	if err := os.WriteFile(py, []byte(`{"token":"python_relinked"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if again, _ := Load(); again.Token != "mat_test_token" {
		t.Errorf("imported again: %q", again.Token)
	}
}

func TestKeysThisBinaryDoesNotKnowAreKeptAsTheyWere(t *testing.T) {
	path := useTempPath(t)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	original := `{"version":2,"token":"t","from_2_1":{"a":[1,2]},"counter":12345678901234567890,` +
		`"printers":[{"serial":"S1","access_code":"c","printer_side":"kept"}]}`
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	c.Token = "u"
	if err := Save(c); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	var from21 struct {
		A []int `json:"a"`
	}
	_ = json.Unmarshal(got["from_2_1"], &from21)
	if string(got["token"]) != `"u"` || string(got["counter"]) != "12345678901234567890" || len(from21.A) != 2 {
		t.Errorf("saved %s", raw)
	}
	var printers []map[string]any
	_ = json.Unmarshal(got["printers"], &printers)
	if len(printers) != 1 || printers[0]["printer_side"] != "kept" || printers[0]["serial"] != "S1" {
		t.Errorf("a printer's unknown key was lost: %s", got["printers"])
	}
}

func TestABrokenConfigIsNeverOverwritten(t *testing.T) {
	path := useTempPath(t)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.WriteFile(path, []byte("{not json"), 0o600)
	c, err := Load()
	var broken *BrokenError
	if !errors.As(err, &broken) || c.Version != Version {
		t.Fatalf("Load = %+v, %v", c, err)
	}
	var ro *ReadOnlyError
	if err := Save(Config{Token: "x"}); !errors.As(err, &ro) {
		t.Fatalf("Save = %v, want a ReadOnlyError", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "{not json" {
		t.Errorf("the broken config was overwritten: %q", raw)
	}
}

func TestAConfigFromANewerClientIsNotWritten(t *testing.T) {
	path := useTempPath(t)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.WriteFile(path, []byte(`{"version":3,"token":"t"}`), 0o600)
	_, err := Load()
	var newer *NewerError
	if !errors.As(err, &newer) || newer.Version != 3 {
		t.Fatalf("Load error %v", err)
	}
	if ReadOnly() == "" {
		t.Error("a newer config must be read-only")
	}
}

func TestSecretsCanComeFromFiles(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	codeFile := filepath.Join(dir, "code")
	_ = os.WriteFile(tokenFile, []byte("mat_from_file\n"), 0o600)
	_ = os.WriteFile(codeFile, []byte("87654321\n"), 0o600)
	c := Config{Token: "ignored", TokenFile: tokenFile, Printers: []Printer{{Serial: "S", AccessCode: "ignored", AccessCodeFile: codeFile}}}
	if tok, err := c.TokenValue(); err != nil || tok != "mat_from_file" {
		t.Errorf("TokenValue = %q, %v", tok, err)
	}
	if code, err := c.Printers[0].AccessCodeValue(); err != nil || code != "87654321" {
		t.Errorf("AccessCodeValue = %q, %v", code, err)
	}
	if tok, err := (Config{TokenFile: filepath.Join(dir, "missing")}).TokenValue(); err != nil || tok != "" {
		t.Errorf("a token_file not written yet: %q, %v; want not linked, no error", tok, err)
	}
	if _, err := (Config{TokenFile: dir}).TokenValue(); err == nil || !strings.Contains(err.Error(), dir) {
		t.Errorf("a token_file that cannot be read: %v, want an error naming it", err)
	}
	if _, err := (Printer{AccessCodeFile: filepath.Join(dir, "missing")}).AccessCodeValue(); err == nil {
		t.Error("a missing access_code_file must be an error")
	}
	if tok, _ := (Config{Token: "inline"}).TokenValue(); tok != "inline" {
		t.Errorf("inline token %q", tok)
	}
}

func TestSecretPathExpandsTheHomeFolderOnly(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got := SecretPath("~/secrets/token"); got != filepath.Join(home, "secrets", "token") {
		t.Errorf("SecretPath(~/secrets/token) = %q", got)
	}
	for _, p := range []string{filepath.Join(home, "x"), "relative/token", "~other/token"} {
		if got := SecretPath(p); got != p {
			t.Errorf("SecretPath(%q) = %q, want it unchanged", p, got)
		}
	}
}

func TestSaveTokenWritesAHomeRelativeTokenFileWhereItReadsIt(t *testing.T) {
	useTempPath(t)
	// A home of its own: the run's shared home keeps the token file, so a
	// second run (-count=2) would find it before the first link.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	c := Config{TokenFile: "~/secrets/token"}
	if tok, err := c.TokenValue(); err != nil || tok != "" {
		t.Fatalf("before the first link: %q, %v", tok, err)
	}
	if err := SaveToken(&c, "mat_home"); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(home, "secrets", "token")); string(raw) != "mat_home\n" {
		t.Errorf("token file %q", raw)
	}
	if tok, err := c.TokenValue(); err != nil || tok != "mat_home" {
		t.Errorf("read back %q, %v", tok, err)
	}
	if _, err := os.Stat("~"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a folder named ~ was made: %v", err)
	}
}

func TestSaveTokenReplacesAnExistingTokenFile(t *testing.T) {
	useTempPath(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("mat_old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := Config{TokenFile: tokenFile}
	if err := SaveToken(&c, "mat_new"); err != nil {
		t.Fatal(err)
	}
	if tok, _ := c.TokenValue(); tok != "mat_new" {
		t.Errorf("token %q", tok)
	}
}

func TestSaveTokenDropsThePendingLink(t *testing.T) {
	useTempPath(t)
	c := Config{PendingLink: &PendingLink{Code: "ABCD2345", ClaimSecret: "s"}}
	if err := SavePending(&c); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(); got.PendingLink == nil || got.PendingLink.Code != "ABCD2345" {
		t.Fatalf("pending link not kept: %+v", got.PendingLink)
	}
	if err := SaveToken(&c, "mat_x"); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(); got.PendingLink != nil || got.Token != "mat_x" || c.PendingLink != nil {
		t.Errorf("after the claim: %+v", got)
	}
	if _, err := os.Stat(PendingPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pending_link.json is still there: %v", err)
	}
}

func TestSaveTokenWritesTheTokenFileWhenOneIsSet(t *testing.T) {
	path := useTempPath(t)
	tokenFile := filepath.Join(t.TempDir(), "secrets", "token")
	c := Config{TokenFile: tokenFile}
	if err := SaveToken(&c, "mat_new"); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(tokenFile); string(raw) != "mat_new\n" {
		t.Errorf("token file %q", raw)
	}
	if raw, _ := os.ReadFile(path); bytes.Contains(raw, []byte("mat_new")) {
		t.Errorf("the token went into the config too: %s", raw)
	}
	plain := Config{}
	if err := SaveToken(&plain, "mat_inline"); err != nil {
		t.Fatal(err)
	}
	if again, _ := Load(); again.Token != "mat_inline" {
		t.Errorf("saved token %q", again.Token)
	}
}

func TestLineIsWhatToPutInAReadOnlyConfig(t *testing.T) {
	if got := Line("server", "https://layerdeck.example"); got != `"server": "https://layerdeck.example"` {
		t.Errorf("Line = %q", got)
	}
}

// Valid JSON with a wrongly typed field is as broken as invalid JSON: the
// empty fallback Load returns is never saved over it.
func TestAWronglyTypedFieldMakesTheConfigBrokenAndReadOnly(t *testing.T) {
	path := useTempPath(t)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	original := []byte(`{"version":2,"server":"https://old.example","token":"t","printers":"invalid"}`)
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load()
	var broken *BrokenError
	if !errors.As(err, &broken) || c.Token != "" {
		t.Fatalf("Load = %+v, %v; want a BrokenError and an empty fallback", c, err)
	}
	if ReadOnly() == "" {
		t.Error("a config with a wrongly typed field may be written")
	}
	var ro *ReadOnlyError
	if err := Save(c); !errors.As(err, &ro) {
		t.Errorf("Save of the fallback = %v, want a ReadOnlyError", err)
	}
	c.PendingLink = &PendingLink{Code: "A", ClaimSecret: "s"}
	if err := SavePending(&c); !errors.As(err, &ro) {
		t.Errorf("SavePending = %v, want a ReadOnlyError", err)
	}
	if raw, _ := os.ReadFile(path); !bytes.Equal(raw, original) {
		t.Errorf("the config became %s", raw)
	}
}

// Two configs (two --config files) share one state folder, and the same
// server: each keeps its own pending link, and saving one never drops the
// other's.
func TestTwoConfigsSharingAStateFolderKeepTheirOwnPendingLink(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	a := filepath.Join(t.TempDir(), FileName)
	b := filepath.Join(t.TempDir(), FileName)
	in := func(path string, fn func()) {
		restore := SetPath(path)
		defer restore()
		fn()
	}
	in(a, func() {
		if err := Save(Config{Server: "https://a.example", TokenFile: tokenFile}); err != nil {
			t.Fatal(err)
		}
		chmodReadOnly(t, a)
		c := mustLoad(t)
		c.PendingLink = &PendingLink{Code: "AAAA2345", ClaimSecret: "secret-a"}
		if err := SavePending(&c); err != nil {
			t.Fatal(err)
		}
	})
	in(b, func() {
		if err := Save(Config{Server: "https://a.example"}); err != nil {
			t.Fatal(err)
		}
		c := mustLoad(t)
		if c.PendingLink != nil {
			t.Errorf("config b read config a's claim: %+v", c.PendingLink)
		}
		if err := SavePending(&c); err != nil { // drops b's pending link, which is none
			t.Fatal(err)
		}
	})
	in(a, func() {
		if c := mustLoad(t); c.PendingLink == nil || c.PendingLink.ClaimSecret != "secret-a" {
			t.Errorf("config a lost its claim: %+v", c.PendingLink)
		}
	})
}

// A server change saves the new server, then removes the pending link. A
// crash between the two leaves the old server's claim on disk; the next
// run must not use it for the new server.
func TestACrashBetweenSavingTheConfigAndDroppingThePendingLinkSendsNoClaim(t *testing.T) {
	path := useTempPath(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := Save(Config{Server: "https://old.example", TokenFile: tokenFile}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	c := mustLoad(t)
	c.PendingLink = &PendingLink{Code: "OLD00000", ClaimSecret: "old-secret"}
	if err := SavePending(&c); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil { // the owner makes it writable again
		t.Fatal(err)
	}
	old := removeFile
	removeFile = func(string) error { return errors.New("the process died here") }
	t.Cleanup(func() { removeFile = old })
	next := mustLoad(t)
	next.Server, next.PendingLink, next.TokenFile = "https://new.example", nil, ""
	if err := SavePending(&next); err == nil {
		t.Fatal("the injected failure was not returned")
	}
	if _, err := os.Stat(PendingPath()); err != nil {
		t.Fatalf("the crash should have left the old claim behind: %v", err)
	}
	if got := mustLoad(t); got.ServerOrDefault() != "https://new.example" || got.PendingLink != nil {
		t.Errorf("after the crash: server %s, pending link %+v; the old server's claim must not be used",
			got.ServerOrDefault(), got.PendingLink)
	}
}

// Windows cannot always tell beforehand (an ACL may deny writing): a write
// refused for permission is a read-only config, so a config with a
// token_file keeps its pending link in the state folder.
func TestAWriteRefusedForPermissionIsAReadOnlyConfig(t *testing.T) {
	path := useTempPath(t)
	if err := Save(Config{Server: "https://a.example"}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	old := writeConfig
	writeConfig = func(_ bool, p string, _ []byte) error {
		return &fs.PathError{Op: "rename", Path: p, Err: fs.ErrPermission}
	}
	t.Cleanup(func() { writeConfig = old })
	var ro *ReadOnlyError
	if err := Save(Config{Server: "https://b.example"}); !errors.As(err, &ro) {
		t.Fatalf("Save = %v, want a ReadOnlyError", err)
	}
	c := Config{Server: "https://a.example", TokenFile: filepath.Join(t.TempDir(), "token"),
		PendingLink: &PendingLink{Code: "A", ClaimSecret: "s"}}
	if err := SavePending(&c); err != nil {
		t.Fatalf("SavePending = %v, want the pending link kept in the state folder", err)
	}
	if _, err := os.Stat(PendingPath()); err != nil {
		t.Errorf("no pending-link file: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Error("the config changed")
	}
}

// Windows refuses to replace a config another program holds open. fsx
// tries again for a moment; past that, a config whose file and folder may
// be written is not read-only: the error says another program holds it.
func TestAConfigHeldOpenIsNotReadOnly(t *testing.T) {
	path := useTempPath(t)
	if err := Save(Config{Server: "https://a.example"}); err != nil {
		t.Fatal(err)
	}
	old := writeConfig
	writeConfig = func(_ bool, p string, _ []byte) error {
		return fmt.Errorf("%w; %w", &os.LinkError{Op: "rename", Old: p + ".tmp", New: p, Err: fs.ErrPermission}, fsx.ErrInUse)
	}
	t.Cleanup(func() { writeConfig = old })
	err := Save(Config{Server: "https://b.example"})
	var ro *ReadOnlyError
	if err == nil || errors.As(err, &ro) || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "hold") {
		t.Fatalf("Save = %v, want an error that is not read-only", err)
	}
}

// The first link of a read-only config with a token_file, on every OS
// (Windows CI included): the pending link waits in the state folder, the
// token goes to the file, and the config is never written.
func TestAReadOnlyConfigLinksThroughItsTokenFileOnEveryOS(t *testing.T) {
	path := useTempPath(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := Save(Config{Server: "https://a.example", TokenFile: tokenFile}); err != nil {
		t.Fatal(err)
	}
	chmodReadOnly(t, path)
	before, _ := os.ReadFile(path)
	if ReadOnly() == "" {
		t.Fatal("a read-only config may be written")
	}
	c := mustLoad(t)
	c.PendingLink = &PendingLink{Code: "ABCD2345", ClaimSecret: "s3cret", Server: "https://a.example"}
	if err := SavePending(&c); err != nil {
		t.Fatalf("SavePending = %v", err)
	}
	again := mustLoad(t)
	if again.PendingLink == nil || again.PendingLink.ClaimSecret != "s3cret" {
		t.Fatalf("the next run lost the pending link: %+v", again.PendingLink)
	}
	if err := SaveToken(&again, "mat_new"); err != nil {
		t.Fatal(err)
	}
	if tok, _ := again.TokenValue(); tok != "mat_new" {
		t.Errorf("token %q", tok)
	}
	if _, err := os.Stat(PendingPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the pending link outlived the claim: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Error("the read-only config was written")
	}
}

// Another process may start a new link while this one claims the old: the
// claim removes only its own code.
func TestSaveTokenRemovesOnlyTheClaimItUsed(t *testing.T) {
	path := useTempPath(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := Save(Config{Server: "https://a.example", TokenFile: tokenFile}); err != nil {
		t.Fatal(err)
	}
	chmodReadOnly(t, path)
	newer := mustLoad(t)
	newer.PendingLink = &PendingLink{Code: "NEW23456", ClaimSecret: "n"}
	if err := SavePending(&newer); err != nil {
		t.Fatal(err)
	}
	used := mustLoad(t)
	used.PendingLink = &PendingLink{Code: "OLD23456", ClaimSecret: "o"}
	if err := SaveToken(&used, "mat_x"); err != nil {
		t.Fatal(err)
	}
	if got := mustLoad(t); got.PendingLink == nil || got.PendingLink.Code != "NEW23456" {
		t.Errorf("the other process's pending link was removed: %+v", got.PendingLink)
	}
}

// A Python key this binary knows but whose type is wrong is dropped by the
// import, with a warning that names the key and the file, never the value:
// kept as an extra key it would be written back and make config.v2.json
// broken, locking the user out.
func TestAWronglyTypedPythonKeyIsDroppedByTheImport(t *testing.T) {
	cases := []struct {
		name, python, key, secret string
		check                     func(t *testing.T, c Config)
	}{
		{"token", `{"token":123456789,"server":"https://a.example"}`, "token", "123456789",
			func(t *testing.T, c Config) {
				if c.Token != "" || c.Server != "https://a.example" {
					t.Errorf("imported %+v", c)
				}
			}},
		{"server", `{"token":"mat_ok","server":["https://secret.example"]}`, "server", "secret.example",
			func(t *testing.T, c Config) {
				if c.Server != "" || c.Token != "mat_ok" {
					t.Errorf("imported %+v", c)
				}
			}},
		{"pending_link", `{"token":"mat_ok","pending_link":{"code":5,"claim_secret":"hush"}}`, "pending_link", "hush",
			func(t *testing.T, c Config) {
				if c.PendingLink != nil || c.Token != "mat_ok" {
					t.Errorf("imported %+v", c)
				}
			}},
		{"auto_update", `{"auto_update":"yes"}`, "auto_update", `"yes"`,
			func(t *testing.T, c Config) {
				if c.AutoUpdate != nil {
					t.Errorf("imported %+v", c)
				}
			}},
		{"ams_printers", `{"token":"mat_ok","ams_printers":["S1"]}`, "ams_printers", "S1",
			func(t *testing.T, c Config) {
				if len(c.Printers) != 0 || c.Extra["ams_printers"] != nil {
					t.Errorf("imported %+v", c)
				}
			}},
		{"a key of config.v2.json", `{"token":"mat_ok","update_channel":7,"printers":"x","version":"1","token_file":false}`, "update_channel", "",
			func(t *testing.T, c Config) {
				if len(c.Extra) != 0 || c.Token != "mat_ok" {
					t.Errorf("imported %+v", c)
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useTempPath(t)
			py := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(py, []byte(tc.python), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("LAYERDECK_CONFIG", py)
			var log bytes.Buffer
			t.Cleanup(logx.SetOutput(&log))
			c, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, c)
			if !strings.Contains(log.String(), `"`+tc.key+`"`) || !strings.Contains(log.String(), py) {
				t.Errorf("the warning must name the key and the file: %q", log.String())
			}
			if tc.secret != "" && strings.Contains(log.String(), tc.secret) {
				t.Errorf("the warning shows the value: %q", log.String())
			}
			if again, err := Load(); err != nil || again.Token != c.Token || again.Server != c.Server {
				t.Fatalf("the saved import does not load: %+v, %v", again, err)
			}
			if why := ReadOnly(); why != "" {
				t.Errorf("the saved import is read-only: %s", why)
			}
			if raw, _ := os.ReadFile(Path()); strings.Contains(string(raw), tc.secret) && tc.secret != "" {
				t.Errorf("the bad value was saved: %s", raw)
			}
		})
	}
}

// Whatever reaches Extra, a key the structs know is never written from it.
func TestExtraNeverCarriesAKnownKey(t *testing.T) {
	c := Config{Token: "t", Extra: map[string]json.RawMessage{
		"token": json.RawMessage(`123`), "update_channel": json.RawMessage(`7`), "future": json.RawMessage(`true`)}}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var back Config
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("the written config does not load: %v: %s", err, raw)
	}
	if back.Token != "t" || back.UpdateChannel != "" || string(back.Extra["future"]) != "true" || len(back.Extra) != 1 {
		t.Errorf("round trip %+v", back)
	}
}

func TestLoadReadOnlyImportsThePythonConfigWithoutSavingIt(t *testing.T) {
	path := useTempPath(t)
	py := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(py, []byte(`{"token":"py_token","server":"https://api.layerdeck.net"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAYERDECK_CONFIG", py)
	var log bytes.Buffer
	t.Cleanup(logx.SetOutput(&log))

	c, err := LoadReadOnly()
	if err != nil || c.Token != "py_token" || c.Server != "https://api.layerdeck.net" || c.ImportedFrom != py {
		t.Errorf("LoadReadOnly = %+v, %v", c, err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the config folder was made: %v", err)
	}
	if strings.Contains(log.String(), "imported") {
		t.Errorf("a read-only load said it imported: %s", log.String())
	}
	// Load still imports and saves.
	if _, err := Load(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("Load did not save the import: %v", err)
	}
}

func TestLoadReadOnlyReadsAConfigLikeLoad(t *testing.T) {
	useTempPath(t)
	if err := Save(Config{Token: "tok", Server: "https://layerdeck.example"}); err != nil {
		t.Fatal(err)
	}
	a, errA := Load()
	b, errB := LoadReadOnly()
	if errA != nil || errB != nil || a.Token != b.Token || a.Server != b.Server || b.ImportedFrom != "" {
		t.Errorf("Load %+v %v, LoadReadOnly %+v %v", a, errA, b, errB)
	}
}
