//go:build windows

package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"

	"github.com/layerdeck/cli/internal/netx"
)

type pokes struct{ n atomic.Int32 }

func (p *pokes) Poke() { p.n.Add(1) }

var pipes atomic.Int32

// testPipe is a pipe name of this test's own, under the run's pipe.
func testPipe() string {
	return fmt.Sprintf("%s-%d", Path(), pipes.Add(1))
}

func servePipe(t *testing.T, path string, h Handler) *Server {
	t.Helper()
	srv, err := Listen(path, "daemon-run", h)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
	})
	return srv
}

func TestThePipeNameIsTheRunsOwnElseTheUsers(t *testing.T) {
	if !strings.HasPrefix(Path(), `\\.\pipe\layerdeck-test-`) {
		t.Fatalf("Path() = %q, want the test run's pipe", Path())
	}
	sid, err := ownSID()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAYERDECK_PIPE", "")
	if want := `\\.\pipe\layerdeck-` + sid; Path() != want {
		t.Errorf("Path() = %q, want %q", Path(), want)
	}
	t.Setenv("LAYERDECK_PIPE", `\\server\pipe\layerdeck`)
	if want := `\\.\pipe\layerdeck-` + sid; Path() != want {
		t.Errorf("a pipe on another computer was taken: %q", Path())
	}
}

func TestAPokeReachesTheDaemonOverThePipe(t *testing.T) {
	path := testPipe()
	p := &pokes{}
	servePipe(t, path, p)
	if err := Poke(context.Background(), netx.Dial(), path, time.Second); err != nil {
		t.Fatal(err)
	}
	if p.n.Load() != 1 {
		t.Errorf("%d pokes", p.n.Load())
	}
}

func TestNoDaemonOnThePipeIsQuickAndSaysSo(t *testing.T) {
	start := time.Now()
	err := Poke(context.Background(), netx.Dial(), testPipe(), PokeTimeout)
	if !errors.Is(err, ErrNoDaemon) {
		t.Errorf("err %v, want ErrNoDaemon", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %s", took)
	}
}

func TestASecondDaemonOnThePipeIsRefused(t *testing.T) {
	path := testPipe()
	servePipe(t, path, &pokes{})
	if _, err := Listen(path, "second", &pokes{}); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("err %v, want ErrAlreadyRunning", err)
	}
}

func TestANameThatIsNotALocalPipeIsRefused(t *testing.T) {
	if _, err := Listen(`\\server\pipe\layerdeck`, "x", &pokes{}); err == nil {
		t.Error("Listen took a pipe on another computer")
	}
	if err := Poke(context.Background(), netx.Dial(), `C:\layerdeck\control.sock`, PokeTimeout); !errors.Is(err, ErrNoDaemon) {
		t.Errorf("err %v, want ErrNoDaemon", err)
	}
}

// The DACL holds one entry, protected from inheritance, that allows this
// user and nobody else.
func TestThePipeIsOpenOnlyToThisUser(t *testing.T) {
	path := testPipe()
	servePipe(t, path, &pokes{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := winio.DialPipeContext(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	handle := windows.Handle(conn.(interface{ Fd() uintptr }).Fd())
	sd, err := windows.GetSecurityInfo(handle, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		t.Errorf("the DACL is not protected (%v, control %#x)", err, control)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if dacl.AceCount != 1 {
		t.Fatalf("%d entries, want 1", dacl.AceCount)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	own, _ := ownSID()
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || sid.String() != own {
		t.Errorf("entry: type %d for %s, want an allow for %s", ace.Header.AceType, sid.String(), own)
	}
}

func TestTheClientsSIDIsRead(t *testing.T) {
	path := testPipe()
	ln, err := winio.ListenPipe(path, &winio.PipeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	read := make(chan struct{})
	dialed := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		c, err := winio.DialPipeContext(ctx, path)
		dialed <- err
		if err == nil {
			<-read // the client stays until clientSID has read it
			_ = c.Close()
		}
	}()
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	got, err := clientSID(conn)
	close(read)
	if derr := <-dialed; derr != nil {
		t.Fatal(derr)
	}
	own, _ := ownSID()
	if err != nil || got != own {
		t.Errorf("clientSID = %q, %v; want %q", got, err, own)
	}
}

// Pipe names are global to the computer: the client talks to a pipe only
// when a process of this user serves it. This run's own pipe passes.
func TestThePipesServerIsCheckedToBeThisUser(t *testing.T) {
	path := testPipe()
	servePipe(t, path, &pokes{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := dialControl(ctx, nil, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	own, _ := ownSID()
	if err := checkServer(conn, path, own); err != nil {
		t.Errorf("checkServer: %v", err)
	}
	err = checkServer(conn, path, "S-1-5-21-1-2-3-1001")
	if !errors.Is(err, errForeignPipe) || errors.Is(err, ErrNoDaemon) {
		t.Errorf("a pipe served by another SID: err %v, want errForeignPipe", err)
	}
}
