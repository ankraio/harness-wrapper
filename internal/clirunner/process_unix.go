//go:build unix

package clirunner

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup starts the harness in its own process group and makes
// cancellation kill the whole group, so helper processes a harness spawns do not outlive
// the request.
func configureProcessGroup(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		if command.Process == nil {
			return nil
		}
		return syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}
}
