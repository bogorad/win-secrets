package main

import (
	"os/exec"
	"slices"
	"strings"
	"syscall"
)

func configureWSLCommand(cmd *exec.Cmd) {
	// WSL sends the raw text after -- to the user's shell. Escape only the
	// Windows arguments so the shell command keeps its own quoting.
	args := slices.Clone(cmd.Args)
	for i := range args[:len(args)-1] {
		args[i] = syscall.EscapeArg(args[i])
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CmdLine: strings.Join(args, " ")}
}
