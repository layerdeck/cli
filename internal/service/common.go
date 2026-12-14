package service

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/style"
)

func (e Env) getenv(name string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(name)
}

func (e Env) sleep(d time.Duration) {
	if e.Sleep != nil {
		e.Sleep(d)
		return
	}
	time.Sleep(d)
}

// refuseRoot refuses a change made as root. The unit is the person's
// own, in their home, and root passes access(2) on a read-only file, so
// a unit managed elsewhere would look like Layerdeck's own.
func (e Env) refuseRoot(action string) error {
	if e.UID != 0 {
		return nil
	}
	return fmt.Errorf("this runs as root, but the Layerdeck service is a per-user one: it runs as your own user, from your home. Run it as that user, without sudo: %s",
		hint.Command("service", action))
}

// inRoot is a system-wide folder under e.Root.
func (e Env) inRoot(dir string) string { return filepath.Join(e.Root, dir) }

// exists is true for a path that is there, a symlink to nowhere too.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// linkTarget is " (a link to X)" for a symlink, else "".
func linkTarget(path string) string {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		if target, err := os.Readlink(path); err == nil {
			return " (a link to " + target + ")"
		}
	}
	return ""
}

// notRunning is the message for a managed unit that runs another program.
func notRunning(what, path, program string) error {
	return fmt.Errorf("%s at %s does not run %s, so Layerdeck leaves it alone. Point it at this program where it is configured, or remove it there and run: %s",
		what, path, program, hint.Command("service", "install"))
}

// refuseDelete is the message for uninstalling a unit managed elsewhere.
func refuseDelete(what, who, path string) error {
	return fmt.Errorf("%s is managed outside Layerdeck (%s): %s%s. Layerdeck will not delete it. Remove it where it is configured",
		what, who, path, linkTarget(path))
}

// failed is a command that failed while doing what, with the fix.
func failed(what string, err error, fix string) error {
	return fmt.Errorf("could not %s: %w. %s", what, err, style.Capital(fix))
}

// writeFile writes a unit file Layerdeck owns: the folder made, the file
// replaced whole, readable by the service manager.
func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
