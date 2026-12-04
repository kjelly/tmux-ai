//go:build unix

package cmd

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func setPRReviewCommandCancellation(command *exec.Cmd) {
	// A reviewer can itself launch subprocesses, for example mise and go run.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
