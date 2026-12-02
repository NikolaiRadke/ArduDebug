//go:build windows

package main

import (
	"os/exec"
	"strconv"
	"syscall"
)

const createNoWindow = 0x08000000

// prepareChild starts a child without a console window.
func prepareChild(cmd *exec.Cmd) {
	hideWindow(cmd)
}

// hideWindow keeps console programs (arduino-cli, avr-gdb) from opening a window.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}

// stopProcess ends a child and everything it started.
func stopProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	kill := exec.Command("taskkill", "/pid", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
	hideWindow(kill)
	_ = kill.Run()
}

// exeSuffix of programs on this system.
func exeSuffix() string { return ".exe" }
