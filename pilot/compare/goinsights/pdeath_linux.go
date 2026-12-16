package main

import (
	"os"
	"syscall"
)

// dieWithParent asks Linux to send SIGTERM if the runner dies without stopping us,
// so a killed benchmark never leaves a server behind.
func dieWithParent() {
	_, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_SET_PDEATHSIG, uintptr(syscall.SIGTERM), 0)
	if os.Getppid() == 1 {
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	}
}
