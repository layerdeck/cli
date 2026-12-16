package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/layerdeck/cli/internal/ams"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/slicercache"
	"github.com/layerdeck/cli/internal/version"
	"github.com/layerdeck/cli/internal/watcher"
)

// amsDriver is the driver layerdeck ams reaches printers with; tests point
// it at a fake printer.
var amsDriver = func() *bambu.Driver { return &bambu.Driver{} }

// runAMS is layerdeck ams until it is done or interrupted.
func runAMS(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runAMSWith(ctx, args, os.Stdin, launch.IsTerminal(os.Stdin), stdout, stderr)
}

// runAMSWith is runAMS with its input and whether that is a terminal.
func runAMSWith(ctx context.Context, args []string, stdin io.Reader, terminal bool, stdout, stderr io.Writer) int {
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	return ams.Main(ctx, args, ams.Env{
		Stdin: stdin, Stdout: stdout, Stderr: stderr, Terminal: terminal, Getenv: os.Getenv,
		Client: api.NewClient("layerdeck/"+version.Version, netx.Dial()), Driver: amsDriver(),
		Dial: netx.Dial(), Socket: control.Path(), Host: api.HostLabel(), Instance: watcher.NewInstance(),
		LocalPreview: slicercache.Default().Preview,
	})
}
