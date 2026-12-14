// Package config is the client's declarative settings, in config.v2.json.
// On the first run it imports the Python scripts' config.json once and
// never changes it. Keys this binary does not know are written back as
// they were read, so an older binary never drops what a newer one wrote.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/state"
)

const (
	Version       = 2
	DefaultServer = "https://api.layerdeck.net"
	FileName      = "config.v2.json"
)

// PendingLink is a link the user has not approved yet. Server is the
// server it was started with (Task 23); a link imported from Python has
// none and belongs to the config's server.
type PendingLink struct {
	Code        string `json:"code"`
	ClaimSecret string `json:"claim_secret"`
	Server      string `json:"server,omitempty"`
}

// Printer is one printer's local settings (Python's ams_printers entry).
type Printer struct {
	Serial         string `json:"serial"`
	PrinterID      string `json:"printer_id,omitempty"`
	Name           string `json:"name,omitempty"`
	IP             string `json:"ip,omitempty"`
	AMSModel       string `json:"ams_model,omitempty"`
	AccessCode     string `json:"access_code,omitempty"`
	AccessCodeFile string `json:"access_code_file,omitempty"`
	CertSHA256     string `json:"cert_sha256,omitempty"`
	FTPSCertSHA256 string `json:"ftps_cert_sha256,omitempty"`
	CAFile         string `json:"ca_file,omitempty"`
	// Enabled false turns the printer's watcher off: the daemon does not
	// follow it. Unset is on.
	Enabled *bool                      `json:"enabled,omitempty"`
	Extra   map[string]json.RawMessage `json:"-"`
}

// On is whether the daemon follows the printer: unless "enabled" is false.
func (p Printer) On() bool { return p.Enabled == nil || *p.Enabled }

// Config is the whole file.
type Config struct {
	Version       int          `json:"version"`
	Server        string       `json:"server,omitempty"`
	Site          string       `json:"site,omitempty"`
	Token         string       `json:"token,omitempty"`
	TokenFile     string       `json:"token_file,omitempty"`
	PendingLink   *PendingLink `json:"pending_link,omitempty"`
	AutoUpdate    *bool        `json:"auto_update,omitempty"`
	UpdateChannel string       `json:"update_channel,omitempty"`
	AMSPreview    *bool        `json:"ams_preview,omitempty"`
	// CrashReports turns crash reports off when false (internal/telemetry).
	// Unset is on: reports are sent until a person turns them off, and an
	// explicit false is that person's choice, kept by every later write.
	CrashReports *bool `json:"crash_reports,omitempty"`
	// RemoteUpdate lets the website start an update of this computer
	// (the listen stream's update event) unless false. Unset is on.
	RemoteUpdate *bool                      `json:"remote_update,omitempty"`
	Printers     []Printer                  `json:"printers,omitempty"`
	ImportedFrom string                     `json:"imported_from,omitempty"`
	Extra        map[string]json.RawMessage `json:"-"`
}

// CrashReportsOn is whether crash reports are sent: unless crash_reports
// is false.
func (c Config) CrashReportsOn() bool { return c.CrashReports == nil || *c.CrashReports }

// RemoteUpdateOn is whether the website may start an update: unless
// remote_update is false.
func (c Config) RemoteUpdateOn() bool { return c.RemoteUpdate == nil || *c.RemoteUpdate }

// ServerOrDefault is the saved API address, or the public one.
func (c Config) ServerOrDefault() string {
	if c.Server != "" {
		return c.Server
	}
	return DefaultServer
}

// SecretPath is the one resolver for secret files, for reading and for
// writing them: "~/x" (and "~\\x" on Windows) is x in the home folder.
func SecretPath(path string) string {
	rest, ok := strings.CutPrefix(path, "~/")
	if !ok && runtime.GOOS == "windows" {
		rest, ok = strings.CutPrefix(path, `~\`)
	}
	if !ok {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, rest)
}

func readSecret(path string) (string, error) {
	path = SecretPath(path)
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("cannot read the secret file %s: %w", path, err)
	}
	first, _, _ := strings.Cut(string(raw), "\n")
	return strings.TrimSpace(first), nil
}

// TokenValue is the API token: the first line of token_file when one is
// set, else token. A token_file that does not exist yet means "not linked"
// (the first link writes it); any other failure to read it is an error.
func (c Config) TokenValue() (string, error) {
	if c.TokenFile != "" {
		token, err := readSecret(c.TokenFile)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return token, err
	}
	return c.Token, nil
}

// AccessCodeValue is the printer's access code: access_code_file when set,
// else access_code.
func (p Printer) AccessCodeValue() (string, error) {
	if p.AccessCodeFile != "" {
		return readSecret(p.AccessCodeFile)
	}
	return p.AccessCode, nil
}

var (
	mu       sync.RWMutex
	override string
)

func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

// Dir is the config folder: %LOCALAPPDATA%\Layerdeck on Windows, else
// $XDG_CONFIG_HOME/layerdeck or ~/.config/layerdeck, next to Python's
// config.json.
func Dir() string {
	if runtime.GOOS == "windows" {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			base = filepath.Join(home(), "AppData", "Local")
		}
		return filepath.Join(base, "Layerdeck")
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "layerdeck")
	}
	return filepath.Join(home(), ".config", "layerdeck")
}

// Path is the --config file, else Dir()/config.v2.json.
func Path() string {
	mu.RLock()
	defer mu.RUnlock()
	if override != "" {
		return override
	}
	return filepath.Join(Dir(), FileName)
}

// SetPath is --config FILE. restore puts the old one back.
func SetPath(path string) (restore func()) {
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

// PythonPath is config_path() in layerdeck_print.py: $LAYERDECK_CONFIG,
// else $XDG_CONFIG_HOME/layerdeck/config.json, else
// ~/.config/layerdeck/config.json, on every OS.
func PythonPath() string {
	if p := os.Getenv("LAYERDECK_CONFIG"); p != "" {
		return p
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(home(), ".config")
	}
	return filepath.Join(base, "layerdeck", "config.json")
}

// BrokenError: the config cannot be read as a Layerdeck config (not JSON,
// or a field of the wrong type). It is never overwritten.
type BrokenError struct {
	Path string
	Err  error
}

func (e *BrokenError) Error() string {
	return fmt.Sprintf("the config %s cannot be read as a Layerdeck config (%v). Fix it or delete it", e.Path, e.Err)
}

// NewerError: a newer layerdeck wrote the config.
type NewerError struct {
	Path    string
	Version int
}

func (e *NewerError) Error() string {
	return fmt.Sprintf("the config %s is version %d, written by a newer layerdeck. Update this one", e.Path, e.Version)
}

// ReadOnlyError: the config must not be written.
type ReadOnlyError struct{ Path, Reason string }

func (e *ReadOnlyError) Error() string {
	return fmt.Sprintf("the config %s is read-only: %s", e.Path, e.Reason)
}

// TokenFileError: token_file is someone else's to change.
type TokenFileError struct{ Path, Reason string }

func (e *TokenFileError) Error() string {
	return fmt.Sprintf("cannot write the new token to the token file %s: %s", e.Path, e.Reason)
}

// Line is one line to put in a config by hand: "key": value.
func Line(key string, value any) string {
	raw, _ := json.Marshal(value)
	return fmt.Sprintf("%q: %s", key, raw)
}

// Load reads the config. When there is none yet, it imports Python's
// config.json once and saves the import. A broken (including a wrongly
// typed field) or newer config gives an error and an empty fallback: a
// caller that would change the config, the credentials or the queue stops
// on the error instead of acting on the fallback.
func Load() (Config, error) { return load(true) }

// LoadReadOnly is Load for a command that only looks (status, doctor): it
// writes nothing. When there is no config yet, Python's config.json is
// imported in memory only, with ImportedFrom set; the next Load saves it.
func LoadReadOnly() (Config, error) { return load(false) }

func load(save bool) (Config, error) {
	path := Path()
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		var c Config
		if err := json.Unmarshal(raw, &c); err != nil {
			return Config{Version: Version}, &BrokenError{Path: path, Err: err}
		}
		if c.Version > Version {
			return Config{Version: Version}, &NewerError{Path: path, Version: c.Version}
		}
		c.Version = Version
		if c.PendingLink == nil {
			c.PendingLink = loadPending(c.ServerOrDefault())
		}
		return c, nil
	case !errors.Is(err, fs.ErrNotExist):
		return Config{Version: Version}, err
	}
	c, from, err := importPython()
	if err != nil || from == "" {
		return Config{Version: Version, PendingLink: loadPending(DefaultServer)}, err
	}
	if !save {
		return c, nil
	}
	if err := Save(c); err != nil {
		logx.Warnf("imported the settings of %s but could not save them to %s (%v); using them for this run", from, path, err)
	} else {
		logx.Infof("imported the settings of %s into %s; %s is left as it was", from, path, from)
	}
	return c, nil
}

// Test seams: the atomic write Save makes, and the removal of the
// pending-link file.
var (
	writeConfig = func(shared bool, path string, data []byte) error {
		if shared {
			return fsx.WriteAtomicShared(path, data)
		}
		return fsx.WriteAtomic(path, data)
	}
	removeFile = os.Remove
)

// PendingPath is where this config keeps a pending link it cannot hold
// itself (a read-only config with a token_file): a file of its own in the
// state folder, named from the config's absolute path.
func PendingPath() string { return state.PendingPath(Path()) }

// pendingFile is PendingPath's content: the link, and whose it is.
type pendingFile struct {
	Config      string `json:"config"`
	Server      string `json:"server"`
	Code        string `json:"code"`
	ClaimSecret string `json:"claim_secret"`
}

func configAbs() string {
	if abs, err := filepath.Abs(Path()); err == nil {
		return abs
	}
	return filepath.Clean(Path())
}

func readPending() (pendingFile, error) {
	var p pendingFile
	raw, err := os.ReadFile(PendingPath())
	if err != nil {
		return p, err
	}
	err = json.Unmarshal(raw, &p)
	return p, err
}

// loadPending is this config's pending link for server, or nil. A file
// that names another config, or another server (one a crash left behind
// after a server change was saved), is ignored and left alone: its claim
// secret is never sent to this server.
func loadPending(server string) *PendingLink {
	p, err := readPending()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil || p.Code == "" || p.ClaimSecret == "":
		logx.Warnf("the pending link %s is not usable (%v); a new link will start", PendingPath(), err)
		return nil
	case p.Config != configAbs():
		return nil
	case p.Server != server:
		logx.Infof("the pending link %s was started with %s, not %s; a new link will start", PendingPath(), p.Server, server)
		return nil
	}
	return &PendingLink{Code: p.Code, ClaimSecret: p.ClaimSecret, Server: p.Server}
}

// removePending removes this config's pending-link file. With claimed set
// (the code a claim just used) it removes the file only when it holds that
// code: another process may have started a new link meanwhile.
func removePending(claimed string) error {
	if claimed != "" {
		if p, err := readPending(); err == nil && p.Code != claimed {
			return nil
		}
	}
	if err := removeFile(PendingPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// SavePending keeps c.PendingLink (nil drops it) where the next run finds
// it: in the config when it may be written, else, with a token_file set,
// in PendingPath(), with this config's path and server, leaving the config
// untouched. A read-only config without a token_file cannot be linked:
// that is the *ReadOnlyError. The config is saved before the file is
// removed; a crash between the two leaves a file for the old server, which
// loadPending ignores.
func SavePending(c *Config) error { return savePending(c, "") }

func savePending(c *Config, claimed string) error {
	err := lockedSave(*c)
	var ro *ReadOnlyError
	switch {
	case err == nil:
		return removePending(claimed)
	case !errors.As(err, &ro) || c.TokenFile == "":
		return err
	case c.PendingLink == nil:
		return removePending(claimed)
	}
	data, err := json.Marshal(pendingFile{Config: configAbs(), Server: c.ServerOrDefault(),
		Code: c.PendingLink.Code, ClaimSecret: c.PendingLink.ClaimSecret})
	if err != nil {
		return err
	}
	logx.Infof("%v; the pending link waits in %s and the token will go to %s", ro, PendingPath(), SecretPath(c.TokenFile))
	return fsx.WriteAtomic(PendingPath(), append(data, '\n'))
}

// ReadOnly says why the config must not be written, or "" when it may be.
func ReadOnly() string {
	path := Path()
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&fs.ModeSymlink != 0 {
			target, _ := filepath.EvalSymlinks(path)
			return fmt.Sprintf("it is a link to %s (managed elsewhere, such as Nix). Change that file instead", target)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Sprintf("it cannot be read (%v)", err)
		}
		// The whole file, as Load reads it: valid JSON with a wrongly typed
		// field is as broken as invalid JSON.
		var whole Config
		if err := json.Unmarshal(raw, &whole); err != nil {
			return fmt.Sprintf("it cannot be read as a Layerdeck config (%v). Fix it or delete it", err)
		}
		if whole.Version > Version {
			return fmt.Sprintf("it is version %d, written by a newer layerdeck", whole.Version)
		}
		// On Windows Go reports the read-only attribute as a mode without
		// the owner write bit.
		if fi.Mode().Perm()&0o200 == 0 {
			return "it has no write permission for its owner (read-only, or managed by an administrator?)"
		}
		if err := writable(path); err != nil {
			return fmt.Sprintf("it cannot be opened for writing (%v)", err)
		}
	}
	dir := filepath.Dir(path)
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		if err := writable(dir); err != nil {
			return fmt.Sprintf("its folder %s cannot be written (%v)", dir, err)
		}
	}
	return ""
}

// Save writes the config atomically, 0600, unless it must not be written.
// The default folder is Layerdeck's own and is made 0700; a --config
// file's folder may be shared and is never changed. A write refused for
// permission (a read-only file or an ACL on Windows) is a *ReadOnlyError,
// as ReadOnly would have said had it known. A file another program holds
// open (fsx.ErrInUse, after fsx has tried again for a moment) is not: it
// is a plain error, unless ReadOnly now finds a reason.
func Save(c Config) error {
	path := Path()
	if why := ReadOnly(); why != "" {
		return &ReadOnlyError{Path: path, Reason: why}
	}
	c.Version = Version
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	mu.RLock()
	shared := override != ""
	mu.RUnlock()
	if err := writeConfig(shared, path, data); err != nil {
		if errors.Is(err, fsx.ErrInUse) {
			// Windows: another program holds the file open, or an ACL
			// denies replacing it; ReadOnly opens it to tell which.
			if why := ReadOnly(); why != "" {
				return &ReadOnlyError{Path: path, Reason: why}
			}
			return fmt.Errorf("could not replace the config %s (%w). Close the program that holds it and try again", path, err)
		}
		if errors.Is(err, fs.ErrPermission) {
			return &ReadOnlyError{Path: path, Reason: fmt.Sprintf("it cannot be written (%v). Make it writable, or put the change in it by hand", err)}
		}
		return err
	}
	return nil
}

// tokenFileReadOnly says why the token file must not be replaced, or "".
// A missing file may be created. The new token is written through a temp
// file beside it, so its folder must be writable too.
func tokenFileReadOnly(path string) string {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Sprintf("it cannot be read (%v)", err)
	case fi.Mode()&fs.ModeSymlink != 0:
		target, _ := filepath.EvalSymlinks(path)
		return fmt.Sprintf("it is a link to %s (managed elsewhere, such as agenix, sops-nix or Nix). Put the new token there yourself", target)
	case !fi.Mode().IsRegular():
		return "it is not a regular file"
	case fi.Mode().Perm()&0o200 == 0:
		return "it has no write permission for its owner (managed by an administrator?). Put the new token there yourself"
	}
	return tokenFolderReadOnly(filepath.Dir(path))
}

// tokenFolderReadOnly says why the token file's folder cannot take the new
// token, or "". It mirrors fsx.WriteAtomicShared, which makes the missing
// folders with os.MkdirAll and then writes into dir: a folder that exists
// must be writable; a missing one is fine only when the nearest path above
// it that exists is a folder this user can write (create into). A file, or
// anything else that is not a folder, where a folder should be is refused,
// as MkdirAll would refuse it.
func tokenFolderReadOnly(dir string) string {
	fix := "Choose a token_file in a folder you can write"
	for p := dir; ; {
		st, err := os.Stat(p)
		switch {
		case err == nil && !st.IsDir() && p == dir:
			return fmt.Sprintf("its folder %s is not a folder. %s", dir, fix)
		case err == nil && !st.IsDir():
			return fmt.Sprintf("its folder %s cannot be made, because %s is not a folder. %s", dir, p, fix)
		case err == nil:
			if err := writable(p); err != nil {
				if p == dir {
					return fmt.Sprintf("its folder %s cannot be written (%v). %s", dir, err, fix)
				}
				return fmt.Sprintf("its folder %s cannot be made, because %s cannot be written (%v). %s", dir, p, err, fix)
			}
			return ""
		case !errors.Is(err, fs.ErrNotExist):
			// ENOTDIR (a file higher up), EACCES and the like: MkdirAll
			// would fail on them too.
			return fmt.Sprintf("its folder %s cannot be made (%v). %s", dir, err, fix)
		}
		up := filepath.Dir(p)
		if up == p {
			return fmt.Sprintf("its folder %s cannot be made: nothing above it exists. %s", dir, fix)
		}
		p = up
	}
}

// CheckTokenFile says whether a new token can be saved where c keeps it:
// nil without token_file (the config's own read-only check covers that
// case), else nil or the *TokenFileError SaveToken would return. link
// calls it before it starts, so no link is spent, and no live token is
// minted, for a token that cannot be saved.
func CheckTokenFile(c Config) error {
	if c.TokenFile == "" {
		return nil
	}
	path := SecretPath(c.TokenFile)
	if why := tokenFileReadOnly(path); why != "" {
		return &TokenFileError{Path: path, Reason: why}
	}
	return nil
}

// SaveToken stores a new token and drops the pending link it came from.
// With token_file set it writes that file (0600, atomically, never
// changing its folder), leaves token unset, and keeps the rest with
// SavePending, so a read-only config is never written; else it saves the
// token in the config.
func SaveToken(c *Config, token string) error {
	claimed := ""
	if c.PendingLink != nil {
		claimed = c.PendingLink.Code
	}
	c.PendingLink = nil
	if c.TokenFile == "" {
		c.Token = token
		if err := lockedSave(*c); err != nil {
			return err
		}
		return removePending(claimed)
	}
	if err := CheckTokenFile(*c); err != nil {
		return err
	}
	path := SecretPath(c.TokenFile)
	c.Token = ""
	if err := fsx.WriteAtomicShared(path, []byte(token+"\n")); err != nil {
		return err
	}
	return savePending(c, claimed)
}

// lockWait is how long Update, SavePending and SaveToken wait for another
// process that changes the config; tests shorten it.
var lockWait = 2 * time.Second

// LockPath is the lock file beside the config, taken by every change that
// loads, changes and saves it.
func LockPath() string { return Path() + ".lock" }

// lockForeign is fsx.LockForeign; a test swaps it to fail the owner check.
var lockForeign = fsx.LockForeign

// lock takes LockPath. The default folder is Layerdeck's own and is made
// private; a --config file's folder is made when missing and otherwise left
// as it is. A --config file in a folder this user does not own (one it may
// still write, through a group) is locked in this user's state folder
// instead (state.ConfigLockPath): that keeps this user's processes apart,
// though not those of the folder's owner, which lock beside the file.
func lock() (*fsx.Lock, error) {
	path := LockPath()
	mu.RLock()
	shared := override != ""
	mu.RUnlock()
	var l *fsx.Lock
	var err error
	if shared {
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			l, err = lockForeign(path, lockWait)
		}
		if unsafe := (*fsx.UnsafeDirError)(nil); errors.As(err, &unsafe) {
			path = state.ConfigLockPath(Path())
			l, err = fsx.TryLock(path, lockWait)
		}
	} else {
		l, err = fsx.TryLock(path, lockWait)
	}
	if errors.Is(err, fsx.ErrBusy) {
		return nil, fmt.Errorf("the config %s is being changed by another Layerdeck process (its lock %s is %w). Try again in a moment",
			Path(), path, err)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot lock the config %s through %s (%w)", Path(), path, err)
	}
	return l, nil
}

// lockedSave is Save under the config's lock. A config that must not be
// written is refused before the lock is taken, so no lock file is made
// beside it.
func lockedSave(c Config) error {
	if why := ReadOnly(); why != "" {
		return &ReadOnlyError{Path: Path(), Reason: why}
	}
	l, err := lock()
	if err != nil {
		return err
	}
	defer func() { _ = l.Unlock() }() // the save's own error is the one that counts
	return Save(c)
}

// Update loads the config, lets change change it and saves it when change
// says it did, all under the config's lock, so that two processes never
// save over each other's change. A config that must not be written is the
// *ReadOnlyError, before change runs. A config that cannot be read is
// Load's error, and is never written. An error from change is returned and
// nothing is saved.
func Update(change func(c *Config) (changed bool, err error)) error {
	if why := ReadOnly(); why != "" {
		return &ReadOnlyError{Path: Path(), Reason: why}
	}
	l, err := lock()
	if err != nil {
		return err
	}
	defer func() { _ = l.Unlock() }()
	c, err := Load()
	if err != nil {
		return err
	}
	changed, err := change(&c)
	if err != nil || !changed {
		return err
	}
	return Save(c)
}
