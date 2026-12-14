package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// spawnHidden starts script in a hidden PowerShell that outlives this
// process: out of this console's process group, and out of its job when
// the job allows that (an SSH session's job ends its processes with it).
func spawnHidden(script string) error {
	if testing.Testing() {
		return errors.New("a test may not start PowerShell")
	}
	start := func(flags uint32) error {
		cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden",
			"-EncodedCommand", encodePowerShell(script))
		cmd.Dir = os.TempDir()
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	flags := uint32(windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP)
	if err := start(flags | windows.CREATE_BREAKAWAY_FROM_JOB); err == nil {
		return nil
	}
	return start(flags)
}
