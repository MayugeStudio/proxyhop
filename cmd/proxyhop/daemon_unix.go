//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// spawnDetached starts exe in its own session, so closing the terminal does
// not send it SIGHUP.
func spawnDetached(exe string, args []string, dir string) (*os.Process, error) {
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Process, nil
}

// terminate asks proxyhop to stop; 'proxyhop run' exits cleanly on SIGTERM.
func terminate(p *os.Process) error { return p.Signal(syscall.SIGTERM) }
