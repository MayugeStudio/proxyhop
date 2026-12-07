package main

import (
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// spawnDetached starts exe with no console, so no window opens and closing
// the terminal does not end it. It also asks to leave the caller's job
// object, which some terminals use to kill everything they started; when the
// job forbids that, it starts inside the job instead.
func spawnDetached(exe string, args []string, dir string) (*os.Process, error) {
	flags := uint32(windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP)
	start := func(f uint32) (*os.Process, error) {
		cmd := exec.Command(exe, args...)
		cmd.Dir = dir
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: f}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return cmd.Process, nil
	}
	if p, err := start(flags | windows.CREATE_BREAKAWAY_FROM_JOB); err == nil {
		return p, nil
	}
	return start(flags)
}

// terminate ends proxyhop. A detached process has no console to receive
// Ctrl+C, so there is no gentler signal to send; open tunnels drop either way.
func terminate(p *os.Process) error { return p.Kill() }
