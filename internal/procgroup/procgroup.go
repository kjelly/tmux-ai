// Package procgroup keeps helper processes out of the terminal's foreground
// process group.
package procgroup

import (
	"os/exec"
	"syscall"
)

// Isolate starts command in its own process group. A terminal sends Ctrl+C to
// the whole foreground group, which would kill a helper such as git, gh or ps
// before the runner can decide whether to stop or cancel. Canceling the
// command's context still ends it. Use it only for noninteractive helpers.
func Isolate(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
