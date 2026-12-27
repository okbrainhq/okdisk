//go:build linux

package server

import (
	"os/exec"
	"syscall"
)

func configureProcAttr(cmd *exec.Cmd, killOnParentDeath bool) {
	if killOnParentDeath {
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Setpgid:   true,
			Pdeathsig: syscall.SIGKILL,
		}
	}
}
