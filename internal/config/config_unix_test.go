//go:build unix

package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestTheSavedConfigIsPrivateFromTheOutset(t *testing.T) {
	path := useTempPath(t)
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
	if err := Save(Config{Token: "mat_secret", Server: "http://localhost:8080"}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", st.Mode().Perm(), err)
	}
	if dir, _ := os.Stat(filepath.Dir(path)); dir.Mode().Perm() != 0o700 {
		t.Errorf("folder mode %v", dir.Mode().Perm())
	}
	if c, _ := Load(); c.Token != "mat_secret" {
		t.Error("token not saved")
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("the atomic replace left %d files", len(entries))
	}
}

func TestASymlinkedConfigIsReadOnly(t *testing.T) {
	path := useTempPath(t)
	target := filepath.Join(t.TempDir(), "store", "config.v2.json")
	_ = os.MkdirAll(filepath.Dir(target), 0o755)
	_ = os.WriteFile(target, []byte(`{"version":2,"server":"https://a.example"}`), 0o444)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if why := ReadOnly(); !strings.Contains(why, "link") || !strings.Contains(why, target) {
		t.Errorf("ReadOnly() = %q", why)
	}
	var ro *ReadOnlyError
	if err := Save(Config{Server: "https://b.example"}); !errors.As(err, &ro) {
		t.Fatalf("Save = %v", err)
	}
	if fi, _ := os.Lstat(path); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced")
	}
}

func TestAConfigWithoutWritePermissionIsReadOnly(t *testing.T) {
	path := useTempPath(t)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.WriteFile(path, []byte(`{"version":2}`), 0o400)
	if why := ReadOnly(); !strings.Contains(why, "write permission") {
		t.Errorf("ReadOnly() = %q", why)
	}
}

func TestAFolderThatCannotBeWrittenIsReadOnlyAndGetsNoProbeFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write any folder")
	}
	path := useTempPath(t)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"version":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if why := ReadOnly(); !strings.Contains(why, "cannot be written") {
		t.Errorf("ReadOnly() = %q", why)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if why := ReadOnly(); why != "" {
			t.Fatalf("ReadOnly() = %q", why)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("ReadOnly left %d files in the folder, want only the config", len(entries))
	}
}

func TestASharedConfigFolderKeepsItsMode(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "etc-layerdeck")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetPath(filepath.Join(shared, FileName)))
	if err := Save(Config{Server: "https://a.example"}); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(shared); st.Mode().Perm() != 0o755 {
		t.Errorf("the --config folder became %v", st.Mode().Perm())
	}
}

func TestATokenFileThatIsALinkIsNotReplaced(t *testing.T) {
	useTempPath(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "agenix-token")
	if err := os.WriteFile(target, []byte("mat_managed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "token")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	c := Config{TokenFile: link}
	if tok, err := c.TokenValue(); err != nil || tok != "mat_managed" {
		t.Fatalf("a linked token file is read: %q, %v", tok, err)
	}
	var tf *TokenFileError
	if err := CheckTokenFile(c); !errors.As(err, &tf) {
		t.Fatalf("CheckTokenFile = %v, want a TokenFileError", err)
	}
	if err := SaveToken(&c, "mat_new"); !errors.As(err, &tf) || !strings.Contains(err.Error(), "link") {
		t.Fatalf("SaveToken = %v, want a TokenFileError", err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced")
	}
	if raw, _ := os.ReadFile(target); string(raw) != "mat_managed\n" {
		t.Errorf("the target was written: %q", raw)
	}
}

func TestATokenFileWithoutWritePermissionIsNotReplaced(t *testing.T) {
	useTempPath(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("mat_managed\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	c := Config{TokenFile: tokenFile}
	var tf *TokenFileError
	if err := CheckTokenFile(c); !errors.As(err, &tf) {
		t.Fatalf("CheckTokenFile = %v, want a TokenFileError", err)
	}
	if err := SaveToken(&c, "mat_new"); !errors.As(err, &tf) || !strings.Contains(err.Error(), "write permission") {
		t.Fatalf("SaveToken = %v, want a TokenFileError", err)
	}
	if raw, _ := os.ReadFile(tokenFile); string(raw) != "mat_managed\n" {
		t.Errorf("the token file was written: %q", raw)
	}
}

func TestATokenFileInAFolderThatCannotBeWrittenIsNotReplaced(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes every folder")
	}
	useTempPath(t)
	dir := filepath.Join(t.TempDir(), "secrets")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "token") // does not exist yet
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	c := Config{TokenFile: tokenFile}
	var tf *TokenFileError
	if err := CheckTokenFile(c); !errors.As(err, &tf) || !strings.Contains(err.Error(), "cannot be written") {
		t.Fatalf("CheckTokenFile = %v, want a TokenFileError", err)
	}
	if err := CheckTokenFile(Config{}); err != nil {
		t.Errorf("no token_file: %v", err)
	}
}

// A token_file whose folder is missing passes only when WriteAtomicShared
// could make it: the nearest folder that exists must be writable, and no
// file may stand where a folder should be. Nothing is created by the check.
func TestATokenFileWhoseFolderCannotBeMadeIsNotReplaced(t *testing.T) {
	useTempPath(t)
	t.Run("a missing folder under a 0500 folder", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes every folder")
		}
		locked := filepath.Join(t.TempDir(), "locked")
		if err := os.Mkdir(locked, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		c := Config{TokenFile: filepath.Join(locked, "secrets", "token")}
		var tf *TokenFileError
		if err := CheckTokenFile(c); !errors.As(err, &tf) {
			t.Fatalf("CheckTokenFile = %v, want a TokenFileError", err)
		}
		if err := SaveToken(&c, "mat_new"); !errors.As(err, &tf) {
			t.Fatalf("SaveToken = %v, want a TokenFileError", err)
		}
		if _, err := os.Stat(filepath.Join(locked, "secrets")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a folder was made: %v", err)
		}
	})
	t.Run("a parent that is a regular file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "not-a-folder")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tokenFile := range []string{
			filepath.Join(file, "token"),            // the folder itself is a file
			filepath.Join(file, "secrets", "token"), // a file higher up
		} {
			c := Config{TokenFile: tokenFile}
			var tf *TokenFileError
			if err := CheckTokenFile(c); !errors.As(err, &tf) {
				t.Errorf("CheckTokenFile(%s) = %v, want a TokenFileError", tokenFile, err)
			}
		}
	})
	t.Run("a missing folder under a writable one", func(t *testing.T) {
		tokenFile := filepath.Join(t.TempDir(), "a", "b", "token")
		c := Config{TokenFile: tokenFile}
		if err := CheckTokenFile(c); err != nil {
			t.Fatalf("CheckTokenFile = %v, want nil: WriteAtomicShared makes the folders", err)
		}
		if _, err := os.Stat(filepath.Dir(tokenFile)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the check made a folder: %v", err)
		}
		if err := SaveToken(&c, "mat_new"); err != nil {
			t.Fatal(err)
		}
		if tok, _ := c.TokenValue(); tok != "mat_new" {
			t.Errorf("token %q", tok)
		}
	})
}

func TestATokenFileIsPrivate(t *testing.T) {
	useTempPath(t)
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("mat_old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := Config{TokenFile: tokenFile}
	if err := SaveToken(&c, "mat_new"); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(tokenFile); st.Mode().Perm() != 0o600 {
		t.Errorf("token file mode %v", st.Mode().Perm())
	}
}

// A read-only config (here a Nix store symlink) with a token_file can be
// linked: the pending link waits in the state folder, the token goes to
// the file, and the config is never touched.
func TestAReadOnlyConfigWithATokenFileKeepsThePendingLinkInTheStateFolder(t *testing.T) {
	path := useTempPath(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	target := filepath.Join(t.TempDir(), "store", FileName)
	_ = os.MkdirAll(filepath.Dir(target), 0o755)
	original := `{"version":2,"server":"https://a.example","token_file":"` + tokenFile + `"}`
	if err := os.WriteFile(target, []byte(original), 0o444); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(PendingPath())

	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	c.PendingLink = &PendingLink{Code: "ABCD2345", ClaimSecret: "s3cret"}
	if err := SavePending(&c); err != nil {
		t.Fatalf("SavePending = %v", err)
	}
	if st, err := os.Stat(PendingPath()); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("pending_link.json: %v", err)
	}
	if again, _ := Load(); again.PendingLink == nil || again.PendingLink.ClaimSecret != "s3cret" {
		t.Fatalf("the next run lost the pending link: %+v", again.PendingLink)
	}
	if err := SaveToken(&c, "mat_new"); err != nil {
		t.Fatal(err)
	}
	if tok, _ := c.TokenValue(); tok != "mat_new" {
		t.Errorf("token %q", tok)
	}
	if _, err := os.Stat(PendingPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pending_link.json outlived the claim: %v", err)
	}
	if raw, _ := os.ReadFile(target); string(raw) != original {
		t.Errorf("the read-only config was written: %s", raw)
	}

	plain := Config{PendingLink: &PendingLink{Code: "X", ClaimSecret: "y"}}
	var ro *ReadOnlyError
	if err := SavePending(&plain); !errors.As(err, &ro) {
		t.Errorf("without a token_file: %v, want a ReadOnlyError", err)
	}
}
