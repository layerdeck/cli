package daemon

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/account"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
)

// withAccount runs the account part against the fake server every every,
// with w as the watchers.
func withAccount(w *fakeWatchers, every time.Duration) func(*Options) {
	return func(o *Options) {
		client := o.Client
		o.Watchers = w
		o.AccountEvery = every
		o.Account = func(ctx context.Context, server, token string) ([]account.Remote, error) {
			return account.Fetch(ctx, client, server, token)
		}
	}
}

func remote(id, serial, name, ip string) map[string]string {
	return map[string]string{"id": id, "serial": serial, "name": name, "local_ip": ip, "model": "P1S"}
}

func entryOf(t *testing.T, serial string) (config.Printer, bool) {
	t.Helper()
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range c.Printers {
		if p.Serial == serial {
			return p, true
		}
	}
	return config.Printer{}, false
}

// A printer added on the website is written to the config, with its id,
// name and address, and followed at once: the account part asks for a
// reload, so nothing waits for the next look at the config.
func TestANewPrinterOnTheAccountIsWrittenAndFollowedAtOnce(t *testing.T) {
	a := newAPI(t, "tok")
	a.setPrinters(remote("id-a", "A", "Bench", ""), remote("id-b", "B", "Garage", "10.0.0.2"))
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok",
		Printers: []config.Printer{{Serial: "A", PrinterID: "id-a", IP: "10.0.0.1", AccessCode: "12345678"}}})
	start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) {
		withAccount(w, time.Hour)(o)
		o.ConfigPoll = time.Hour
	})
	eventually(t, "B followed", func() bool { return w.isLive("B") })
	b, ok := entryOf(t, "B")
	if !ok || b.PrinterID != "id-b" || b.Name != "Garage" || b.IP != "10.0.0.2" {
		t.Errorf("B in the config: %+v (%v)", b, ok)
	}
	if got, _ := entryOf(t, "A"); got.Name != "Bench" || got.IP != "10.0.0.1" || got.AccessCode != "12345678" {
		t.Errorf("A in the config: %+v", got)
	}
	if !w.isLive("A") || w.starts("A") != 1 {
		t.Errorf("A: live %v, %d starts; a rename must not restart it", w.isLive("A"), w.starts("A"))
	}
}

// The server lists every printer of the workspace with its driver family:
// only the Bambu ones are written into the config and followed, a printer
// of another family is said once at info, by id, and a printer listed
// without a family (an older server) is Bambu.
func TestOnlyTheAccountsBambuPrintersAreWrittenAndFollowed(t *testing.T) {
	logs := captureLog(t)
	a := newAPI(t, "tok")
	withFamily := func(r map[string]string, family string) map[string]string {
		r["family"] = family
		return r
	}
	a.setPrinters(
		withFamily(remote("id-a", "A", "Bench", "10.0.0.1"), "bambu"),
		withFamily(remote("id-p", "P", "Prusa", "10.0.0.5"), "prusa"),
		remote("id-b", "B", "Garage", "10.0.0.2"),
		withFamily(remote("id-q", "Q", "Qidi", "10.0.0.6"), "qidi"),
	)
	w := newWatchers()
	ownConfig(t)
	// Q is in the config with a printer_id, so it is followed until the
	// account is read; then the account has the say.
	save(t, config.Config{Server: a.url(), Token: "tok",
		Printers: []config.Printer{{Serial: "Q", PrinterID: "id-q"}}})
	start(t, filepath.Join(t.TempDir(), "outbox"), withAccount(w, 30*time.Millisecond))
	eventually(t, "A and B followed, Q not, and three reads", func() bool {
		return w.isLive("A") && w.isLive("B") && !w.isLive("Q") && a.printerReads() >= 3
	})
	if w.isLive("P") || w.starts("P") != 0 {
		t.Errorf("P live %v (%d starts); it is not a Bambu printer", w.isLive("P"), w.starts("P"))
	}
	if p, ok := entryOf(t, "P"); ok {
		t.Errorf("the Prusa was written into the config: %+v", p)
	}
	if q, _ := entryOf(t, "Q"); q.Name != "" || q.IP != "" {
		t.Errorf("the Qidi's entry was changed: %+v", q)
	}
	text := logs.String()
	for _, id := range []string{"id-p", "id-q"} {
		line := "INFO the account's printer " + id
		if n := strings.Count(text, line); n != 1 {
			t.Errorf("%d lines for %s, want 1:\n%s", n, id, text)
		}
	}
	if strings.Contains(text, "id-a ") || strings.Contains(text, "id-b ") || strings.Contains(text, "WARNING") {
		t.Errorf("logged:\n%s", text)
	}
}

// A printer taken off the account is no longer followed, and stays in the
// config.
func TestAPrinterGoneFromTheAccountIsNoLongerFollowed(t *testing.T) {
	a := newAPI(t, "tok")
	a.setPrinters(remote("id-a", "A", "", ""), remote("id-b", "B", "", ""))
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok",
		Printers: []config.Printer{{Serial: "A", PrinterID: "id-a"}, {Serial: "B", PrinterID: "id-b"}}})
	start(t, filepath.Join(t.TempDir(), "outbox"), withAccount(w, 30*time.Millisecond))
	eventually(t, "A and B followed", func() bool { return w.isLive("A") && w.isLive("B") })

	a.setPrinters(remote("id-a", "A", "", ""))
	eventually(t, "B no longer followed", func() bool { return !w.isLive("B") })
	if _, ok := entryOf(t, "B"); !ok {
		t.Error("B was removed from the config")
	}
	if !w.isLive("A") || w.starts("A") != 1 {
		t.Errorf("A: live %v, %d starts", w.isLive("A"), w.starts("A"))
	}
}

// Offline from the start, every printer the config knows is followed. Once
// the server answers, the account has the say. A failed read is a warning
// the first time, then a line at info, until a read works.
func TestOfflineFromTheStartFollowsWhatTheConfigKnows(t *testing.T) {
	logs := captureLog(t)
	a := newAPI(t, "tok")
	a.setDown(true)
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok",
		Printers: []config.Printer{{Serial: "A", PrinterID: "id-a"}, {Serial: "B", PrinterID: "id-b"}}})
	start(t, filepath.Join(t.TempDir(), "outbox"), withAccount(w, 30*time.Millisecond))
	eventually(t, "A and B followed, and three failed reads", func() bool {
		return w.isLive("A") && w.isLive("B") && a.printerReads() >= 3
	})
	text := logs.String()
	if n := strings.Count(text, "WARNING could not read the account's printers"); n != 1 {
		t.Errorf("%d warnings for the failed reads, want 1:\n%s", n, text)
	}
	if !strings.Contains(text, "INFO could not read the account's printers") {
		t.Errorf("no info line for a later failed read:\n%s", text)
	}

	a.setPrinters(remote("id-a", "A", "", ""))
	a.setDown(false)
	eventually(t, "B no longer followed", func() bool { return !w.isLive("B") })
	if !w.isLive("A") {
		t.Error("A is no longer followed")
	}
	eventually(t, "the recovery logged", func() bool {
		return strings.Contains(logs.String(), "the account's printers can be read again")
	})
}

// A failed read keeps the last list: what the account left out stays out.
func TestAFailedReadKeepsTheLastList(t *testing.T) {
	a := newAPI(t, "tok")
	a.setPrinters(remote("id-a", "A", "", ""))
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok",
		Printers: []config.Printer{{Serial: "A", PrinterID: "id-a"}, {Serial: "B", PrinterID: "id-b"}}})
	start(t, filepath.Join(t.TempDir(), "outbox"), withAccount(w, 30*time.Millisecond))
	eventually(t, "A followed and B not", func() bool { return w.isLive("A") && !w.isLive("B") && a.printerReads() >= 1 })

	a.setDown(true)
	reads := a.printerReads()
	eventually(t, "two failed reads", func() bool { return a.printerReads() >= reads+2 })
	startsB := w.starts("B")
	time.Sleep(100 * time.Millisecond)
	if w.isLive("B") || w.starts("B") != startsB || !w.isLive("A") {
		t.Errorf("after failed reads: A live %v, B live %v (%d starts)", w.isLive("A"), w.isLive("B"), w.starts("B"))
	}
}

// A read-only config (Nix) is never written, but the account still decides
// which of its printers are followed, and the daemon says once which lines
// to add.
func TestAReadOnlyConfigIsFollowedAsTheAccountSaysAndNotWritten(t *testing.T) {
	logs := captureLog(t)
	a := newAPI(t, "tok")
	a.setPrinters(remote("id-a", "A", "Bench", ""), remote("id-c", "C", "Garage", "10.0.0.3"))
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok",
		Printers: []config.Printer{{Serial: "A", PrinterID: "id-a", AccessCode: "code-SECRET-1"}, {Serial: "B", PrinterID: "id-b"}}})
	path := config.Path()
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	start(t, filepath.Join(t.TempDir(), "outbox"), withAccount(w, 30*time.Millisecond))
	eventually(t, "A followed, B not, and three reads", func() bool {
		return w.isLive("A") && !w.isLive("B") && a.printerReads() >= 3
	})
	if w.isLive("C") {
		t.Error("C, which is not in the config, is followed")
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, before) {
		t.Errorf("the read-only config was written:\n%s", after)
	}
	if _, err := os.Stat(path + ".lock"); !os.IsNotExist(err) {
		t.Errorf("a lock file was made beside the read-only config: %v", err)
	}
	text := logs.String()
	if n := strings.Count(text, "is read-only"); n != 1 {
		t.Errorf("the lines to add were logged %d times, want once:\n%s", n, text)
	}
	for _, want := range []string{`"name": "Bench"`, `"serial":"C"`, `"printer_id":"id-c"`, `"ip":"10.0.0.3"`} {
		if !strings.Contains(text, want) {
			t.Errorf("the log does not say to add %s:\n%s", want, text)
		}
	}
	if strings.Contains(text, "code-SECRET-1") {
		t.Errorf("the log shows the access code:\n%s", text)
	}
}

// No token reads nothing; a link starts a read at once, and a relink reads
// again at once with the new token.
func TestALinkReadsTheAccountAtOnce(t *testing.T) {
	a := newAPI(t, "tok", "new")
	a.setPrinters(remote("id-a", "A", "", ""))
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Server: a.url()})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), withAccount(w, time.Hour))
	time.Sleep(100 * time.Millisecond)
	if n := a.printerReads(); n != 0 {
		t.Fatalf("%d reads without a token", n)
	}

	save(t, config.Config{Server: a.url(), Token: "tok", Printers: []config.Printer{{Serial: "A", PrinterID: "id-a"}}})
	reload(t, r)
	eventually(t, "a read after the link", func() bool { return a.printerReads() == 1 })
	save(t, config.Config{Server: a.url(), Token: "new", Printers: []config.Printer{{Serial: "A", PrinterID: "id-a"}}})
	reload(t, r)
	eventually(t, "a read after the relink", func() bool { return a.printerReads() == 2 })
}

// The account part runs, and status lists it nowhere among the printers.
func TestTheAccountPartIsNotAPrinter(t *testing.T) {
	a := newAPI(t, "tok")
	a.setPrinters(remote("id-a", "A", "", ""))
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok", Printers: []config.Printer{{Serial: "A", PrinterID: "id-a"}}})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), withAccount(w, time.Hour))
	eventually(t, "the account part running", func() bool {
		for _, p := range r.d.sup.States() {
			if p.Name == AccountName && p.State == "running" {
				return true
			}
		}
		return false
	})
	eventually(t, "A followed", func() bool { return w.isLive("A") })
	st := statusOf(t, r)
	if len(st.Printers) != 1 || st.Printers[0].Name != "printer/A" {
		t.Errorf("printers %+v", st.Printers)
	}
}

// accountPart is the account part of a daemon that is not running, with
// read as its read of the account, and a config with the token tok.
func accountPart(t *testing.T, read func(ctx context.Context, server, token string) ([]account.Remote, error)) *accountWorker {
	t.Helper()
	ownConfig(t)
	save(t, config.Config{Server: "https://api.example", Token: "tok",
		Printers: []config.Printer{{Serial: "A", PrinterID: "id-a"}}})
	d := New(Options{Account: read, AccountEvery: time.Hour})
	return &accountWorker{d: d}
}

func noReport(string, string) {}

// A config that cannot be written for a reason other than read-only (a
// lock held too long, a full disk) is warned about once per cause; the
// same cause again is an info line.
func TestAConfigThatCannotBeWrittenIsWarnedAboutOncePerCause(t *testing.T) {
	logs := captureLog(t)
	w := accountPart(t, func(context.Context, string, string) ([]account.Remote, error) {
		return []account.Remote{{ID: "id-a", Serial: "A", Name: "Bench"}}, nil
	})
	cause := errors.New("no space left on device")
	w.update = func(func(*config.Config) (bool, error)) error { return cause }
	for range 3 {
		w.read(t.Context(), noReport)
	}
	cause = errors.New("input/output error")
	w.read(t.Context(), noReport)
	text := logs.String()
	if n := strings.Count(text, "WARNING could not write the account's printers"); n != 2 {
		t.Errorf("%d warnings, want one per cause:\n%s", n, text)
	}
	if n := strings.Count(text, "INFO could not write the account's printers"); n != 2 {
		t.Errorf("%d info lines for the repeats, want 2:\n%s", n, text)
	}
}

// "printers": [] in a read-only config, and an account with nothing to
// add: nothing changes, so nothing is said.
func TestAReadOnlyConfigWithAnEmptyListSaysNothing(t *testing.T) {
	logs := captureLog(t)
	w := accountPart(t, func(context.Context, string, string) ([]account.Remote, error) {
		return []account.Remote{{ID: "id-x"}}, nil
	})
	path := config.Path()
	if err := os.WriteFile(path, []byte(`{"version":2,"server":"https://api.example","token":"tok","printers":[]}`), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	w.read(t.Context(), noReport)
	if text := logs.String(); strings.Contains(text, "read-only") || strings.Contains(text, "WARNING") {
		t.Errorf("logged:\n%s", text)
	}
}

// A token the server refuses is named as such, with the command that
// links this computer again, not as a network problem.
func TestARefusedTokenIsNamedWhenTheAccountIsRead(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		logs := captureLog(t)
		w := accountPart(t, func(context.Context, string, string) ([]account.Remote, error) {
			return nil, &api.HTTPError{Status: status}
		})
		var detail string
		w.read(t.Context(), func(_, d string) { detail = d })
		if !strings.Contains(detail, "token") || !strings.Contains(detail, hint.Command("link")) ||
			strings.Contains(detail, "check the network") {
			t.Errorf("%d: detail = %q", status, detail)
		}
		if !strings.Contains(logs.String(), "WARNING") {
			t.Errorf("%d: not warned:\n%s", status, logs.String())
		}
	}
}

// A token paused after a 401 reads nothing; when the server takes it
// again, the account part reads at once, not at its next turn.
func TestTheAccountIsReadAtOnceWhenAPausedTokenIsAcceptedAgain(t *testing.T) {
	var reads atomic.Int32
	w := accountPart(t, func(context.Context, string, string) ([]account.Remote, error) {
		reads.Add(1)
		return nil, nil
	})
	d := w.d
	_, _, mark := d.settings()
	d.reject(mark)
	states := make(chan string, 8)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx, func(state, _ string) { states <- state }) }()
	if s := <-states; s != "idle" || reads.Load() != 0 {
		t.Fatalf("state %q, %d reads with a paused token", s, reads.Load())
	}
	d.accepted(mark)
	eventually(t, "a read once the token is accepted", func() bool { return reads.Load() == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
