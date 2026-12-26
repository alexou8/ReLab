//go:build windows

package proc

import (
	"fmt"
	"os/exec"
	"syscall"
)

// KillMethod names how KillSelf and KillGroup end a process on this platform,
// so output and recordings can say what was actually done.
const KillMethod = "TerminateProcess"

var generateConsoleCtrlEvent = syscall.NewLazyDLL("kernel32.dll").NewProc("GenerateConsoleCtrlEvent")

// KillSelf ends the calling process with TerminateProcess. It returns only if
// the call failed.
func KillSelf() error {
	self, err := syscall.GetCurrentProcess()
	if err != nil {
		return err
	}
	return syscall.TerminateProcess(self, 1)
}

// Isolate puts a command in its own process group before it starts. It is also
// what makes TerminateGroup possible: a console control event is addressed to a
// group, and without its own the command would share this process's.
func Isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// TerminateGroup asks an isolated command to shut down with CTRL_BREAK, which
// the Go runtime delivers as os.Interrupt. It fails when the two processes do
// not share a console, and the caller then has only KillGroup left.
func TerminateGroup(cmd *exec.Cmd) error {
	ok, _, err := generateConsoleCtrlEvent.Call(
		uintptr(syscall.CTRL_BREAK_EVENT), uintptr(cmd.Process.Pid))
	if ok == 0 {
		return fmt.Errorf("proc: send CTRL_BREAK to process %d: %w", cmd.Process.Pid, err)
	}
	return nil
}

// KillGroup ends an isolated command. A ReLab worker starts no processes of its
// own, so the process is the whole group.
func KillGroup(cmd *exec.Cmd) error {
	return cmd.Process.Kill()
}
