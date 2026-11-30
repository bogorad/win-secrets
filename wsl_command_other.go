//go:build !windows

package main

import "os/exec"

func configureWSLCommand(cmd *exec.Cmd) {}
