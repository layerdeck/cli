package printhook

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Options are the print command's arguments (layerdeck_print.py's
// argparse). Options may come before or after the path, as the slicer
// passes the path alone.
type Options struct {
	GCode, Server, Preview      string
	Link, DryRun, Flush, Listen bool
}

var errHelp = errors.New("help")

// ParseArgs reads the arguments. "--" ends the options.
func ParseArgs(args []string) (Options, error) {
	var o Options
	var paths []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			paths = append(paths, args[i+1:]...)
			break
		}
		name, value, hasValue := strings.Cut(a, "=")
		switch name {
		case "-h", "--help":
			return o, errHelp
		case "--server", "--preview":
			if !hasValue {
				if i+1 >= len(args) {
					return o, fmt.Errorf("%s needs a value", name)
				}
				i++
				value = args[i]
			}
			if name == "--server" {
				o.Server = value
			} else {
				o.Preview = value
			}
			continue
		case "--link", "--dry-run", "--flush", "--listen":
			if hasValue {
				return o, fmt.Errorf("%s takes no value", name)
			}
			switch name {
			case "--link":
				o.Link = true
			case "--dry-run":
				o.DryRun = true
			case "--flush":
				o.Flush = true
			case "--listen":
				o.Listen = true
			}
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			return o, fmt.Errorf("unknown option %s", a)
		}
		paths = append(paths, a)
	}
	if len(paths) > 1 {
		return o, fmt.Errorf("one G-code file at a time, got %d", len(paths))
	}
	if len(paths) == 1 {
		o.GCode = paths[0]
	}
	// link and listen save the config; a dry run saves nothing.
	if o.DryRun && (o.Link || o.Listen) {
		return o, errors.New("--dry-run is for a print only: it cannot go with --link or --listen")
	}
	return o, nil
}

// PathGiven reports whether args name a G-code file, even when they do not
// parse. Such a run is the slicer's, and it must exit 0. An unknown option
// may have taken the next argument as its value, so that argument counts as
// a path only when it is an existing file: "--unknown foo" is a usage error
// (exit 2), "--bogus /tmp/plate.gcode" from a slicer line is not.
func PathGiven(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, _, hasValue := strings.Cut(a, "=")
		switch {
		case a == "--":
			return i+1 < len(args)
		case a == "-" || !strings.HasPrefix(a, "-"):
			return true
		case !hasValue && (name == "--server" || name == "--preview" || name == "--config"):
			i++
		case hasValue, name == "--link", name == "--dry-run", name == "--flush", name == "--listen", name == "-h", name == "--help":
		case i+1 < len(args) && !strings.HasPrefix(args[i+1], "-"):
			if isFile(args[i+1]) {
				return true
			}
			i++
		}
	}
	return false
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
