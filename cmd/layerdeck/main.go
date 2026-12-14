// Command layerdeck is the Layerdeck client: the slicer hook, linking this
// computer, the website's Test button, the outbox and the printers on this
// network. It speaks the protocol of the Python scripts Layerdeck serves
// (layerdeck_print.py 1.6.12).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printers"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/version"
)

const usage = `layerdeck: Layerdeck's client in one file.

    layerdeck                             # in a terminal: the status and settings screen, else the overview
    layerdeck PATH.gcode                  # the slicer hook (print is the default)
    layerdeck print PATH.gcode --dry-run  # print the payload, post nothing
    layerdeck print PATH.gcode --flush    # how much goes to purging, and how to cut it
    layerdeck print PATH.gcode --preview OUT.png   # write the plate preview, post nothing
    layerdeck init [--non-interactive]    # set this computer up, step by step, see init --help
    layerdeck link                        # link this computer to your account
    layerdeck unlink                      # revoke its token and clear what it saved
    layerdeck uninstall [--dry-run] [--yes]   # remove the client, its service, config and state
    layerdeck run                         # the daemon: the website's Test button and saved items
    layerdeck status [--json]             # what the daemon does, and what is wrong with its fix
    layerdeck doctor [--offline]          # check the setup, changing nothing
    layerdeck service install | uninstall | restart   # run the daemon in the background
    layerdeck listen                      # the Test button and saved items, when no daemon runs
    layerdeck outbox [flush | clear --rejected | clear --other-servers]   # what waits to be sent
    layerdeck printers [--seconds N] [--json]   # printers here: LAN-only or cloud, bound or not
    layerdeck ams [--serial SN] [--dry-run]     # sync a printer's AMS trays once, see ams --help
    layerdeck update [--channel C] [--check] [--to VERSION]   # install the newest signed release
    layerdeck verify                      # check this binary against its signed manifest
    layerdeck logs [-n N] [-f]            # the daemon's recent log lines
    layerdeck config get [KEY] | set KEY VALUE   # one setting, see config --help
    layerdeck version [-v] [--short] [--offline] [--json]   # also --version, and whether a newer release is out

Every command takes --config FILE (default: config.v2.json in the config folder).
`

// Commands of later phases. They are known names, so they are never taken
// for a G-code path.
var later = map[string]bool{}

// known is every first argument that names a command, never a G-code path.
func known(name string) bool {
	switch name {
	case "help", "-h", "--help", "version", "--version", "link", "listen", "print", "outbox", "printers", "run", "status", "doctor", "service", "ams", "update", "verify", "logs", "config", "unlink", "uninstall":
		return true
	}
	if name == "init" {
		return true
	}
	return later[name]
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// slicerCall reports whether args are the slicer's call: a G-code path is
// among them. A known command is never one, except print with a path.
func slicerCall(args []string) bool {
	if len(args) > 0 && known(args[0]) {
		return args[0] == "print" && printhook.PathGiven(args[1:])
	}
	return printhook.PathGiven(args)
}

func run(args []string, stdout, stderr io.Writer) int {
	rest, cfgPath, err := takeConfig(args)
	if err != nil {
		lines(stderr).Error("layerdeck: ", err.Error(), out.Fix{})
		// rest has the valid --config pairs taken out, so the command is
		// worked out as on the success path: "--config a outbox --config"
		// is outbox's usage error, not a slicer call with the path "outbox".
		if slicerCall(rest) { // the slicer's call: log it, never fail the slice
			logx.Setup(printhook.LogPath())
			logx.Warnf("layerdeck: %v; this slice is not recorded; fix the post-processing line", err)
			logx.Close()
			return 0
		}
		return 2
	}
	if cfgPath != "" {
		defer config.SetPath(cfgPath)()
		// Every command a message prints carries this --config, as an
		// absolute path: the slicer's working folder is not the person's.
		abs, err := filepath.Abs(cfgPath)
		if err != nil {
			abs = cfgPath
		}
		defer hint.SetConfig(abs)()
	}
	args = rest
	if len(args) == 0 {
		// In a terminal the status screen, else the overview. Python's
		// bundle printed its usage here and exited 0: a slicer line that
		// lost its path must still not fail the slice.
		return runScreen(stdout, stderr)
	}
	command := args[0]
	switch {
	case command == "help" || command == "-h" || command == "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case command == "version" || command == "--version":
		return runVersion(context.Background(), args[1:], stdout, stderr)
	case later[command]:
		lines(stderr).Fail(fmt.Sprintf("layerdeck %s is not in this pre-release yet", command))
		return 2
	case command == "link":
		return printhook.Main(append([]string{"--link"}, args[1:]...), stdout, stderr)
	case command == "listen":
		return printhook.Main(append([]string{"--listen"}, args[1:]...), stdout, stderr)
	case command == "print":
		return printhook.Main(args[1:], stdout, stderr)
	case command == "outbox":
		return runOutbox(args[1:], stdout, stderr)
	case command == "run":
		return runDaemonCommand(args[1:], stderr)
	case command == "status":
		return runStatus(context.Background(), args[1:], stdout, stderr)
	case command == "doctor":
		return runDoctor(context.Background(), args[1:], stdout, stderr)
	case command == "printers":
		return runPrinters(args[1:], stdout, stderr)
	case command == "service":
		return runService(context.Background(), args[1:], stdout, stderr)
	case command == "ams":
		return runAMS(args[1:], stdout, stderr)
	case command == "update":
		return runUpdate(context.Background(), args[1:], stdout, stderr)
	case command == "verify":
		return runVerify(context.Background(), args[1:], stdout, stderr)
	case command == "logs":
		return runLogs(args[1:], stdout, stderr)
	case command == "config":
		return runConfig(args[1:], stdout, stderr)
	case command == "unlink":
		return runUnlink(context.Background(), args[1:], stdout, stderr)
	case command == "uninstall":
		return runUninstall(context.Background(), args[1:], stdout, stderr)
	case command == "init":
		return runInit(args[1:], stdout, stderr)
	}
	// Any other first argument is a G-code path, or an option before one:
	// the slicer's call.
	return printhook.Main(args, stdout, stderr)
}

// takeConfig removes --config FILE (or --config=FILE) from anywhere before
// "--" and returns the file. An empty file, or one that starts with "-"
// (an option the person meant, such as --dry-run), is an error: it must
// never mean the default config. On an error it still returns the
// arguments with every valid pair before the bad one removed and the bad
// words (--config and its empty or dash-led value) taken out, what follows kept, so the
// caller can tell a command from a slicer call. A --config that is last
// is kept as it is.
func takeConfig(args []string) ([]string, string, error) {
	errNeedsFile := errors.New("--config needs a file")
	badFile := func(file string) bool { return file == "" || strings.HasPrefix(file, "-") }
	out := []string{}
	path := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return append(out, args[i:]...), path, nil
		case a == "--config":
			if i+1 >= len(args) {
				return append(out, args[i:]...), "", errNeedsFile
			}
			if badFile(args[i+1]) {
				// The bad value goes too, dash-led or empty: kept, "-x" in
				// "--config -x outbox clear" would read as the slicer's
				// option and the command as a slicer call.
				return append(out, args[i+2:]...), "", errNeedsFile
			}
			path = args[i+1]
			i++
		case strings.HasPrefix(a, "--config="):
			if file := strings.TrimPrefix(a, "--config="); !badFile(file) {
				path = file
				continue
			}
			return append(out, args[i+1:]...), "", errNeedsFile
		default:
			out = append(out, a)
		}
	}
	return out, path, nil
}

// runOutbox is layerdeck outbox. A config that cannot be read stops every
// action but the listing and help: its fallback is the default server,
// which would flush the queue there or delete every other server's item.
// The listing then shows each item with its own server.
func runOutbox(args []string, stdout, stderr io.Writer) int {
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	cfg, err := config.Load()
	server := cfg.ServerOrDefault()
	if err != nil {
		listing := len(args) == 0 || args[0] == "list" || args[0] == "-h" || args[0] == "--help"
		if !listing {
			lines(stderr).Error("layerdeck outbox: ", err.Error()+". Nothing was sent or deleted",
				out.Try("Fix the config, then run", hint.Command(append([]string{"outbox"}, args...)...)))
			return 1
		}
		lines(stderr).Line(style.Warn, err.Error()+". Listing only", "layerdeck outbox: "+err.Error()+". Listing only")
		server = ""
	}
	token, err := cfg.TokenValue()
	if err != nil {
		lines(stderr).Warn(err.Error())
	}
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	store := printhook.OpenStore(client)
	return outbox.Command(context.Background(), args, store, server, token, stdout, stderr)
}

// discover is the printers command's listener: Bambu's announcements on
// UDP 2021. Tests replace it.
var discover printers.Discover = (&bambu.Driver{}).Discover

// runPrinters is layerdeck printers.
func runPrinters(args []string, stdout, stderr io.Writer) int {
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	return printers.Command(context.Background(), args, discover, stdout, stderr)
}
