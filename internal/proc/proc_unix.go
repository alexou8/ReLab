//go:build unix

package proc

import (
	"os"
	"os/exec"
	"syscall"
)

// KillMethod names how KillSelf and KillGroup end a process on this platform,
// so output and recordings can say what was actually done.
const KillMethod = "SIGKILL"

// KillSelf ends the calling process with SIGKILL. It returns only if the signal
// could not be sent.
func KillSelf() error {
	return syscall.Kill(os.Getpid(), syscall.SIGKILL)
}

// Isolate puts a command in its own process group before it starts, so stopping
// it cannot signal the process that started it.
func Isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// TerminateGroup asks an isolated command's process group to shut down.
func TerminateGroup(cmd *exec.Cmd) error {
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
}

// KillGroup ends an isolated command's process group with SIGKILL.
func KillGroup(cmd *exec.Cmd) error {
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
