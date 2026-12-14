package outbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/style"
)

const usage = `usage: layerdeck outbox [list | flush | clear --rejected | clear --other-servers]

What this computer saved to send later because it could not reach the
server, and why. Background services send it on their own. flush sends it
now.
`

func age(createdAt string) string {
	seconds := time.Since(parseStamp(createdAt)).Seconds()
	for _, u := range []struct {
		unit string
		size float64
	}{{"d", 86400}, {"h", 3600}, {"min", 60}} {
		if seconds >= u.size {
			return fmt.Sprintf("%d %s", int(seconds/u.size), u.unit)
		}
	}
	return fmt.Sprintf("%d s", int(max(seconds, 0)))
}

func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// Command is outbox_main: list (the default), flush, or clear --rejected
// or --other-servers. server and token are the config's; server "" (a
// config that could not be read) lists every item as another server's.
// Servers are compared by their canonical form and shown without a user
// name or password (api.SameServer, api.Shown).
func Command(ctx context.Context, args []string, s *Store, server, token string, stdout, stderr io.Writer) int {
	action := ""
	if len(args) > 0 {
		action = args[0]
	}
	o, e := out.New(stdout, os.Getenv, false), out.New(stderr, os.Getenv, false)
	switch {
	case action == "-h" || action == "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case action == "clear" && len(args) == 2 && (args[1] == "--rejected" || args[1] == "--other-servers"):
		if args[1] == "--other-servers" {
			// Without a server of its own every item would look like
			// another server's.
			if err := api.CheckServer(server); err != nil {
				e.Error("layerdeck outbox clear --other-servers: ", err.Error()+". Nothing was deleted",
					out.Try("Fix the server in the config, then run", hint.Command("outbox", "clear", "--other-servers")))
				return 1
			}
		}
		lock, err := s.lockQueue(time.Time{})
		if err != nil {
			e.Error("layerdeck outbox clear: ", err.Error(), out.Fix{Text: "Try again in a moment"})
			return 1
		}
		defer func() { _ = lock.Unlock() }()
		var files []string
		if args[1] == "--rejected" {
			files = s.RejectedFiles()
		} else {
			// Only an item whose server was read and is another one: an
			// item that cannot be read may be this server's.
			for _, f := range s.Files() {
				if item, err := ReadItem(f); err == nil && !api.SameServer(item.Server, server) {
					files = append(files, f)
				}
			}
		}
		deleted := 0
		var gone []string
		for _, f := range files {
			err := removeFile(f)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				e.Error("layerdeck outbox clear: ", fmt.Sprintf("cannot delete %s (%v)", f, err),
					out.Try("Make "+filepath.Dir(f)+" writable, then run", hint.Command("outbox", "clear", args[1])))
				continue
			}
			deleted++ // a file already gone is as good as deleted
			gone = append(gone, filepath.Base(f))
		}
		if args[1] == "--other-servers" {
			s.noteNotSent(gone, NotSentCleared) // a refused item is noted already
		}
		if deleted < len(files) {
			o.Warn(fmt.Sprintf("deleted %d of %s", deleted, plural(len(files), "item")))
			return 1
		}
		o.Success("deleted " + plural(deleted, "item"))
		return 0
	case action == "flush" && len(args) == 1:
		r := s.Flush(ctx, FlushOptions{Server: server, Token: token, Wait: 30 * time.Second})
		line := fmt.Sprintf("sent %d, refused %d, waiting %d", len(r.Sent), len(r.Rejected), r.Waiting)
		if r.Stopped != "" {
			line += " (" + r.Stopped + ")"
		}
		level := style.Good
		if r.Waiting > 0 || len(r.Rejected) > 0 {
			level = style.Warn
		}
		o.Line(level, line, line)
		if r.OtherServer > 0 {
			o.Info(fmt.Sprintf("%d kept for another server", r.OtherServer))
		}
		if r.Waiting > 0 {
			return 1
		}
		return 0
	case (action == "" || action == "list") && len(args) <= 1:
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
	files := s.Files()
	if len(files) == 0 {
		o.Success(fmt.Sprintf("nothing waiting to send (%s)", s.Dir))
	} else {
		o.Info(fmt.Sprintf("%d waiting to send in %s", len(files), s.Dir))
		rows := [][5]string{{"KIND", "AGE", "TRIES", "WHAT", "LAST ERROR"}}
		for _, f := range files {
			item, err := ReadItem(f)
			if err != nil {
				item = &Item{Kind: "?"}
			}
			what := item.Label
			if what == "" {
				what = filepath.Base(f)
			}
			if err == nil && !api.SameServer(item.Server, server) {
				what += " (for " + api.Shown(item.Server) + ")"
			}
			last := item.LastError
			if last == "" {
				last = "-"
			}
			rows = append(rows, [5]string{item.Kind, age(item.CreatedAt), strconv.Itoa(item.Attempts), what, last})
		}
		var widths [4]int
		for _, r := range rows {
			for i := 0; i < 4; i++ {
				widths[i] = max(widths[i], len([]rune(r[i])))
			}
		}
		for _, r := range rows {
			var b strings.Builder
			for i := 0; i < 4; i++ {
				if i > 0 {
					b.WriteString("  ")
				}
				b.WriteString(r[i] + strings.Repeat(" ", widths[i]-len([]rune(r[i]))))
			}
			row := b.String() + "  " + r[4]
			if r == rows[0] {
				row = o.Style().Bold(row)
			}
			fmt.Fprintln(stdout, row)
		}
	}
	if rejected := s.RejectedFiles(); len(rejected) > 0 {
		o.Warn(fmt.Sprintf("%d refused by the server, kept in %s. Delete them with: %s",
			len(rejected), filepath.Join(s.Dir, "rejected"), hint.Command("outbox", "clear", "--rejected")))
	}
	return 0
}
