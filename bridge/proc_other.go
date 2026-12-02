//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// prepareChild starts a child in its own process group, so that stopping
// it reaches everything it started.
func prepareChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// hideWindow: nothing to hide on Linux and macOS.
func hideWindow(cmd *exec.Cmd) {}

// stopProcess ends a child started with prepareChild. SIGTERM lets the
// bridge reset the board before it exits, as when the IDE ends a session.
func stopProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
		cmd.Process.Signal(syscall.SIGTERM)
	}
}

// exeSuffix of programs on this system.
func exeSuffix() string { return "" }
