//go:build !linux && !windows

package main

import "os/exec"

// Elsewhere cloudflared stays in scopy's process group, so Ctrl+C and a
// closed terminal reach it too.
func prepareChild(cmd *exec.Cmd) {}

func afterStart(cmd *exec.Cmd) {}
