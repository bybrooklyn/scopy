//go:build linux

package main

import (
	"os/exec"
	"syscall"
)

// prepareChild puts cloudflared in its own process group, so Ctrl+C reaches
// only scopy (which then kills it), and has the kernel kill it if scopy dies
// without cleaning up.
func prepareChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

func afterStart(cmd *exec.Cmd) {}
