//go:build unix

package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/netx"
)

type counter struct{ n atomic.Int32 }

func (c *counter) Poke() { c.n.Add(1) }

func serve(t *testing.T, path string, uid int) (*counter, *Server) {
	t.Helper()
	c := &counter{}
	srv, err := Listen(path, "daemon-run", c)
	if err != nil {
		t.Fatal(err)
	}
	if uid >= 0 {
		srv.owner.uid = uid
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
	})
	return c, srv
}

// talk sends the handshake and then each message, and returns the replies.
func talk(t *testing.T, messages ...Message) []Message {
	t.Helper()
	conn, err := net.Dial("unix", Path())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	in := bufio.NewReader(conn)
	var replies []Message
	for _, m := range append([]Message{{Type: "handshake", Version: ProtocolVersion, RunID: "x"}}, messages...) {
		if err := json.NewEncoder(conn).Encode(m); err != nil {
			t.Fatal(err)
		}
		line, err := in.ReadString('\n')
		if err != nil {
			return replies
		}
		var reply Message
		if err := json.Unmarshal([]byte(line), &reply); err != nil {
			t.Fatalf("reply %q: %v", line, err)
		}
		replies = append(replies, reply)
	}
	return replies
}

func TestAPokeReachesTheDaemon(t *testing.T) {
	c, _ := serve(t, Path(), -1)
	if err := Poke(context.Background(), netx.Dial(), Path(), PokeTimeout); err != nil {
		t.Fatal(err)
	}
	if c.n.Load() != 1 {
		t.Errorf("%d pokes", c.n.Load())
	}
}

func TestTheFolderAndTheSocketArePrivate(t *testing.T) {
	serve(t, Path(), -1)
	dir, _ := os.Stat(filepath.Dir(Path()))
	sock, _ := os.Stat(Path())
	if dir.Mode().Perm() != 0o700 || sock.Mode().Perm() != 0o600 {
		t.Errorf("folder %v, socket %v", dir.Mode().Perm(), sock.Mode().Perm())
	}
}

func TestNoDaemonIsQuickAndSaysSo(t *testing.T) {
	started := time.Now()
	err := Poke(context.Background(), netx.Dial(), filepath.Join(filepath.Dir(Path()), "none.sock"), PokeTimeout)
	if !errors.Is(err, ErrNoDaemon) || time.Since(started) > PokeTimeout {
		t.Errorf("err %v after %v", err, time.Since(started))
	}
}

func TestASilentDaemonCostsAtMostTheTimeout(t *testing.T) {
	path := filepath.Join(filepath.Dir(Path()), "silent.sock")
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn) // accepted, then nothing is said
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	started := time.Now()
	if err := Poke(context.Background(), netx.Dial(), path, PokeTimeout); err == nil {
		t.Fatal("a silent daemon was taken as an answer")
	}
	if d := time.Since(started); d > PokeTimeout+100*time.Millisecond {
		t.Errorf("took %v", d)
	}
}

func TestAnUnknownVersionGetsAClearError(t *testing.T) {
	serve(t, Path(), -1)
	conn, err := net.Dial("unix", Path())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = json.NewEncoder(conn).Encode(Message{Type: "handshake", Version: 99, RunID: "x"})
	line, _ := bufio.NewReader(conn).ReadString('\n')
	var reply Message
	_ = json.Unmarshal([]byte(line), &reply)
	if reply.Type != "error" || !strings.Contains(reply.Error, "protocol 1") || !strings.Contains(reply.Error, "99") {
		t.Errorf("reply %+v", reply)
	}
}

// Whatever a client sends as a type is not repeated back: it could be
// anything, a secret included.
func TestAnUnknownTypeIsNotEchoed(t *testing.T) {
	serve(t, Path(), -1)
	replies := talk(t, Message{Type: "token=mat_SENTINEL"}, Message{Type: "outbox.poke"})
	if len(replies) != 3 || replies[1].Type != "error" || replies[1].Error != "unknown message type" || replies[2].Type != "ok" {
		t.Fatalf("replies %+v", replies)
	}
	for _, r := range replies {
		if strings.Contains(r.Type+r.Error, "SENTINEL") {
			t.Errorf("echoed: %+v", r)
		}
	}
}

func TestAnotherUserIsRefused(t *testing.T) {
	c, _ := serve(t, Path(), os.Getuid()+1)
	if err := Poke(context.Background(), netx.Dial(), Path(), PokeTimeout); err == nil {
		t.Fatal("a connection from another user was served")
	}
	if c.n.Load() != 0 {
		t.Error("the poke went through")
	}
}

func TestAStaleSocketIsReplacedAndALiveOneIsNot(t *testing.T) {
	path := Path()
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil { // the file stays, nobody answers
		t.Fatal(err)
	}
	serve(t, path, -1)
	if _, err := Listen(path, "second", &counter{}); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("second Listen: %v", err)
	}
}

// Only a socket nobody refuses to talk on is stale: anything else at the
// path is left alone and Listen says why.
func TestAFileAtTheSocketPathIsNotRemoved(t *testing.T) {
	path := Path()
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	if err := os.WriteFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	_, err := Listen(path, "run", &counter{})
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("Listen = %v, want an error naming %s", err, path)
	}
	if data, rerr := os.ReadFile(path); rerr != nil || string(data) != "mine" {
		t.Errorf("the file was touched: %q, %v", data, rerr)
	}
}

func TestAFolderAtTheSocketPathIsNotRemoved(t *testing.T) {
	path := filepath.Join(filepath.Dir(Path()), "folder.sock")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(path, "run", &counter{}); err == nil {
		t.Fatal("Listen replaced a folder")
	}
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		t.Errorf("the folder was removed: %v", err)
	}
}

// A listener that never accepts is a live daemon that is slow: its socket
// stays.
func TestASocketThatIsNotAnsweredIsNotRemoved(t *testing.T) {
	path := filepath.Join(filepath.Dir(Path()), "slow.sock")
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	if _, err := Listen(path, "second", &counter{}); err == nil {
		t.Fatal("a second daemon took the socket of a live one")
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("the live socket was removed: %v", err)
	}
}

type panicker struct{ n atomic.Int32 }

func (p *panicker) Poke() {
	if p.n.Add(1) == 1 {
		panic("handler failed")
	}
}

func TestAPanickingHandlerDoesNotStopTheServer(t *testing.T) {
	p := &panicker{}
	srv, err := Listen(Path(), "run", p)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(context.Background()) }()
	t.Cleanup(func() { _ = srv.Close() })
	if err := Poke(context.Background(), netx.Dial(), Path(), PokeTimeout); err == nil {
		t.Error("the poke that panicked got an answer")
	}
	if err := Poke(context.Background(), netx.Dial(), Path(), PokeTimeout); err != nil {
		t.Errorf("the server did not survive: %v", err)
	}
}

func TestCloseIsRepeatableAndEndsTheWatcher(t *testing.T) {
	srv, err := Listen(Path(), "run", &counter{})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(context.Background()) }()
	time.Sleep(20 * time.Millisecond)
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := srv.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return")
	}
	select {
	case <-srv.done:
	default:
		t.Error("done is not closed, so the watcher goroutine would stay")
	}
}

// staleSocket leaves a socket file nobody listens on.
func staleSocket(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(filepath.Dir(Path()), name)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.Remove(path)
	t.Cleanup(func() { _ = os.Remove(path) })
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// Only "connection refused" proves nobody listens. Any other way the probe
// fails may be a live daemon, so its socket stays.
func TestADialFailureThatIsNotRefusedLeavesTheSocketAlone(t *testing.T) {
	failures := map[string]error{
		"timeout": &net.OpError{Op: "dial", Net: "unix", Err: os.ErrDeadlineExceeded},
		"eacces":  &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", syscall.EACCES)},
	}
	for name, dialErr := range failures {
		t.Run(name, func(t *testing.T) {
			path := staleSocket(t, name+".sock")
			restore := netx.SetDial(func(context.Context, string, string) (net.Conn, error) { return nil, dialErr })
			defer restore()
			_, err := Listen(path, "second", &counter{})
			if err == nil || !strings.Contains(err.Error(), path) || !errors.Is(err, dialErr) {
				t.Fatalf("Listen = %v, want an error naming %s and wrapping %v", err, path, dialErr)
			}
			if fi, serr := os.Lstat(path); serr != nil || fi.Mode()&os.ModeSocket == 0 {
				t.Errorf("the socket file was removed: %v", serr)
			}
		})
	}
}

func TestAStaleSocketThatCannotBeRemovedSaysWhy(t *testing.T) {
	path := staleSocket(t, "stuck.sock")
	cause := errors.New("operation not permitted")
	old := removeFile
	removeFile = func(string) error { return &os.PathError{Op: "remove", Path: path, Err: cause} }
	defer func() { removeFile = old }()
	_, err := Listen(path, "second", &counter{})
	if err == nil || !strings.Contains(err.Error(), path) || !errors.Is(err, cause) || !strings.Contains(err.Error(), "remove it by hand") {
		t.Errorf("Listen = %v", err)
	}
}
