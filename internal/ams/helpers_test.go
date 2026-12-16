package ams

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/bambu-mqtt/bambutest"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printer/driver"
)

const (
	printerID = "0b0c8a4e-6f43-4a39-9d27-6b1d2a0c9f11"
	testToken = "tok-SENTINEL"
)

// fakeAPI is the Layerdeck server as layerdeck ams uses it: POST
// /v1/printers/{id}/ams answers slots, PUT .../slots/N records the spool.
type fakeAPI struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []map[string]any
	puts   []string
	slots  []map[string]any
	status int
	header http.Header
	answer string
}

func newAPI(t *testing.T) *fakeAPI {
	t.Helper()
	a := &fakeAPI{}
	a.srv = httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status != 0 {
		for k, v := range a.header {
			w.Header()[k] = v
		}
		w.WriteHeader(a.status)
		_, _ = io.WriteString(w, a.answer)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/printers/"+printerID+"/ams":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.bodies = append(a.bodies, body)
		_ = json.NewEncoder(w).Encode(map[string]any{"slots": a.slots})
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/printers/"+printerID+"/slots/"):
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.puts = append(a.puts, strings.TrimPrefix(r.URL.Path, "/v1/printers/"+printerID+"/slots/")+" "+body["spool_id"].(string))
		_, _ = io.WriteString(w, "{}")
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *fakeAPI) sent() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]map[string]any(nil), a.bodies...)
}

func (a *fakeAPI) assigned() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.puts...)
}

func (a *fakeAPI) answerSlots(slots ...map[string]any) {
	a.mu.Lock()
	a.slots = slots
	a.mu.Unlock()
}

func (a *fakeAPI) fail(status int, header http.Header, answer string) {
	a.mu.Lock()
	a.status, a.header, a.answer = status, header, answer
	a.mu.Unlock()
}

// pushall is Python's full-report fixture.
func pushall(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../../testdata/bridge/ams2pro_pushall.json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func pinOf(p *bambutest.Printer) string {
	sum := p.CertificateSHA256()
	return hex.EncodeToString(sum[:])
}

// world is a config, a fake printer and a fake server for one test.
type world struct {
	t       *testing.T
	printer *bambutest.Printer
	api     *fakeAPI
	driver  *bambu.Driver
	stdin   string
	// onRead, when set, runs once, at the first read of stdin: while a
	// person is at the prompt.
	onRead func()
	tty    bool
	env    map[string]string
	// replies is how long replies are read after a write.
	replies      time.Duration
	localPreview func(ctx context.Context, job driver.Job) (driver.Preview, error)
}

func newWorld(t *testing.T) *world {
	t.Helper()
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	t.Cleanup(hint.SetProgram("/opt/ld/layerdeck"))
	p := bambutest.New(t)
	p.SetSnapshot(pushall(t))
	w := &world{t: t, printer: p, api: newAPI(t), env: map[string]string{}, replies: 200 * time.Millisecond,
		driver: &bambu.Driver{MQTTPort: p.MQTTPort, FTPSPort: p.FTPSPort, ConnectTimeout: 5 * time.Second, VersionGrace: 50 * time.Millisecond}}
	w.save(config.Config{Server: w.api.srv.URL, Token: testToken, Printers: []config.Printer{w.entry()}})
	return w
}

// entry is the fake printer's entry, pinned.
func (w *world) entry() config.Printer {
	return config.Printer{Serial: w.printer.Serial, PrinterID: printerID, IP: w.printer.Host,
		AccessCode: w.printer.AccessCode, CertSHA256: pinOf(w.printer)}
}

func (w *world) save(cfg config.Config) {
	w.t.Helper()
	if err := config.Save(cfg); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) config() config.Config {
	w.t.Helper()
	cfg, err := config.Load()
	if err != nil {
		w.t.Fatal(err)
	}
	return cfg
}

// run is layerdeck ams with args; socket is the daemon's, "" for none.
func (w *world) run(socket string, args ...string) (code int, stdout, stderr string) {
	w.t.Helper()
	var out, errOut bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code = Main(ctx, args, Env{
		Stdin: &hookedReader{r: strings.NewReader(w.stdin), hook: w.onRead}, Stdout: &out, Stderr: &errOut, Terminal: w.tty,
		Getenv: func(k string) string { return w.env[k] },
		Client: api.NewClient("layerdeck/test", netx.Dial()), Driver: w.driver,
		Dial: netx.Dial(), Socket: socket, Host: "test-host", Instance: "abcdef012345",
		ReplyWait: w.replies, LocalPreview: w.localPreview,
	})
	return code, out.String(), errOut.String()
}

// noSecret fails the test when a secret shows in text.
func (w *world) noSecret(text ...string) {
	w.t.Helper()
	for _, s := range text {
		for _, secret := range []string{testToken, w.printer.AccessCode} {
			if strings.Contains(s, secret) {
				w.t.Errorf("a secret shows in %q", s)
			}
		}
	}
}

// hookedReader runs hook once, before its first read.
type hookedReader struct {
	r    io.Reader
	hook func()
}

func (h *hookedReader) Read(p []byte) (int, error) {
	if h.hook != nil {
		hook := h.hook
		h.hook = nil
		hook()
	}
	return h.r.Read(p)
}
