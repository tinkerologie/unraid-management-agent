//go:build darwin || linux

package lib

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func cancelProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// cancelProcessGroupWithHook stops the process group, lets inspect examine the
// frozen group, then kills it. SIGKILL also terminates stopped processes.
func cancelProcessGroupWithHook(cmd *exec.Cmd, inspect func(pgid int)) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		pgid := cmd.Process.Pid
		if err := syscall.Kill(-pgid, syscall.SIGSTOP); err == nil {
			inspect(pgid)
		}
		err := syscall.Kill(-pgid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
