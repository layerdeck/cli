//go:build !windows

package main

import "syscall"

// The launcher is for Windows. Elsewhere it builds, for its tests, and
// starts the daemon as a plain child.

func hidden() *syscall.SysProcAttr { return nil }

func killWithMe() error { return nil }
