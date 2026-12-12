//go:build !unix

package clirunner

import "os/exec"

// configureProcessGroup keeps the default cancellation, which kills the harness process.
func configureProcessGroup(command *exec.Cmd) {}
