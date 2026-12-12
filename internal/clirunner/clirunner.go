// Package clirunner runs one harness process in a fresh, private working directory and
// home directory that are removed when the run ends. The process gets a minimal
// environment, never the server's own, so the wrapper's API key and other backends'
// credentials are not visible to it.
package clirunner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/ankraio/harness-wrapper/internal/backend"
)

// passthroughEnvironment names server variables a harness may need to reach its provider
// through a corporate proxy or a private certificate authority.
var passthroughEnvironment = []string{
	"PATH", "LANG", "TZ",
	"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
}

// Workspace is the private directory tree of one run.
type Workspace struct {
	// Directory is the working directory of the process.
	Directory string
	// Home is the process's HOME, where harnesses keep sessions and caches.
	Home string
	// Scratch holds files the server writes for the harness, such as schemas and prompts.
	Scratch string
}

// WriteFile writes a file into the scratch directory and returns its path.
func (workspace Workspace) WriteFile(name string, data []byte) (string, error) {
	path := filepath.Join(workspace.Scratch, filepath.Base(name))
	if writeError := os.WriteFile(path, data, 0o600); writeError != nil {
		return "", writeError
	}
	return path, nil
}

// Invocation is one process to run.
type Invocation struct {
	Arguments []string
	// Environment is added to the minimal base environment.
	Environment map[string]string
	Stdin       string
}

// Result is a finished run.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// Runner runs one executable.
type Runner struct {
	// Executable is the binary name or path.
	Executable string
	// BaseDirectory is where run directories are created; empty means the system default.
	BaseDirectory string
	// MaximumOutputBytes bounds stdout and stderr each.
	MaximumOutputBytes int
}

// Run creates a workspace, asks build for the invocation, runs it, and removes the
// workspace. Cancelling ctx kills the whole process group.
func (runner Runner) Run(ctx context.Context, build func(Workspace) (Invocation, error)) (Result, error) {
	root, createError := os.MkdirTemp(runner.BaseDirectory, "harness-run-")
	if createError != nil {
		return Result{}, backend.NewError(backend.KindUpstream, "could not create a run directory")
	}
	defer func() { _ = os.RemoveAll(root) }()
	workspace := Workspace{
		Directory: filepath.Join(root, "work"),
		Home:      filepath.Join(root, "home"),
		Scratch:   filepath.Join(root, "scratch"),
	}
	for _, directory := range []string{workspace.Directory, workspace.Home, workspace.Scratch, filepath.Join(workspace.Home, "tmp")} {
		if makeError := os.MkdirAll(directory, 0o700); makeError != nil {
			return Result{}, backend.NewError(backend.KindUpstream, "could not prepare the run directory")
		}
	}
	invocation, buildError := build(workspace)
	if buildError != nil {
		return Result{}, buildError
	}

	command := exec.CommandContext(ctx, runner.Executable, invocation.Arguments...)
	command.Dir = workspace.Directory
	command.Env = environment(workspace, invocation.Environment)
	command.Stdin = bytes.NewBufferString(invocation.Stdin)
	maximum := runner.MaximumOutputBytes
	if maximum <= 0 {
		maximum = 16 << 20
	}
	stdout := &limitedBuffer{maximum: maximum}
	stderr := &limitedBuffer{maximum: maximum}
	command.Stdout = stdout
	command.Stderr = stderr
	configureProcessGroup(command)
	command.WaitDelay = 3 * time.Second

	runError := command.Run()
	result := Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: command.ProcessState.ExitCode()}
	if ctx.Err() != nil {
		return result, backend.AsError(ctx.Err())
	}
	if stdout.overflowed {
		return result, backend.NewError(backend.KindUpstream, "the harness produced more than %d bytes of output", maximum)
	}
	if runError != nil {
		var exitError *exec.ExitError
		if errors.As(runError, &exitError) {
			return result, nil
		}
		if errors.Is(runError, exec.ErrNotFound) || errors.Is(runError, os.ErrNotExist) {
			return result, backend.NewError(backend.KindUpstream, "the harness executable %q was not found", runner.Executable)
		}
		return result, backend.NewError(backend.KindUpstream, "the harness could not be started: %v", runError)
	}
	return result, nil
}

func environment(workspace Workspace, extra map[string]string) []string {
	variables := map[string]string{}
	for _, name := range passthroughEnvironment {
		if value, present := os.LookupEnv(name); present {
			variables[name] = value
		}
	}
	if variables["LANG"] == "" {
		variables["LANG"] = "C.UTF-8"
	}
	variables["HOME"] = workspace.Home
	variables["TMPDIR"] = filepath.Join(workspace.Home, "tmp")
	variables["XDG_CONFIG_HOME"] = filepath.Join(workspace.Home, ".config")
	variables["XDG_CACHE_HOME"] = filepath.Join(workspace.Home, ".cache")
	variables["XDG_DATA_HOME"] = filepath.Join(workspace.Home, ".local", "share")
	variables["XDG_STATE_HOME"] = filepath.Join(workspace.Home, ".local", "state")
	variables["NO_COLOR"] = "1"
	variables["TERM"] = "dumb"
	for name, value := range extra {
		variables[name] = value
	}
	list := make([]string, 0, len(variables))
	for name, value := range variables {
		list = append(list, fmt.Sprintf("%s=%s", name, value))
	}
	return list
}

type limitedBuffer struct {
	buffer     bytes.Buffer
	maximum    int
	overflowed bool
}

func (limited *limitedBuffer) Write(data []byte) (int, error) {
	remaining := limited.maximum - limited.buffer.Len()
	if remaining <= 0 {
		limited.overflowed = limited.overflowed || len(data) > 0
		return len(data), nil
	}
	if len(data) > remaining {
		limited.overflowed = true
		limited.buffer.Write(data[:remaining])
		return len(data), nil
	}
	return limited.buffer.Write(data)
}

func (limited *limitedBuffer) Bytes() []byte {
	return limited.buffer.Bytes()
}
