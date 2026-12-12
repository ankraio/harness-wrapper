package clirunner_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/clirunner"
	"github.com/ankraio/harness-wrapper/internal/harness/harnesstest"
)

func TestRunIsolatesEnvironmentAndRemovesWorkspace(t *testing.T) {
	fake := harnesstest.Install(t, "fake-cli", harnesstest.Output{Stdout: "hello"})
	t.Setenv("HARNESS_WRAPPER_API_KEY", "server-secret-must-not-leak")
	t.Setenv("ANTHROPIC_API_KEY", "other-backend-secret")
	var workspace clirunner.Workspace
	result, runError := clirunner.Runner{Executable: "fake-cli"}.Run(context.Background(), func(prepared clirunner.Workspace) (clirunner.Invocation, error) {
		workspace = prepared
		return clirunner.Invocation{Arguments: []string{"--flag"}, Stdin: "input", Environment: map[string]string{"ONLY_THIS": "yes"}}, nil
	})
	if runError != nil || string(result.Stdout) != "hello" || result.ExitCode != 0 {
		t.Fatalf("Run: %+v %v", result, runError)
	}
	environment := fake.Environment(1)
	if environment["ONLY_THIS"] != "yes" || environment["HOME"] != workspace.Home {
		t.Errorf("environment not applied: %v", environment)
	}
	for _, leaked := range []string{"HARNESS_WRAPPER_API_KEY", "ANTHROPIC_API_KEY"} {
		if _, present := environment[leaked]; present {
			t.Errorf("%s leaked into the harness environment", leaked)
		}
	}
	if fake.Stdin(1) != "input" {
		t.Errorf("stdin not passed")
	}
	if _, statError := os.Stat(workspace.Directory); !os.IsNotExist(statError) {
		t.Errorf("workspace not removed")
	}
}

func TestRunTimeoutKillsTheProcess(t *testing.T) {
	harnesstest.Install(t, "slow-cli", harnesstest.Output{Stdout: "late", Sleep: "30"})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, runError := clirunner.Runner{Executable: "slow-cli"}.Run(ctx, func(clirunner.Workspace) (clirunner.Invocation, error) {
		return clirunner.Invocation{}, nil
	})
	var failure *backend.Error
	if !errors.As(runError, &failure) || failure.Kind != backend.KindTimeout {
		t.Fatalf("expected a timeout, got %v", runError)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the process group was not killed promptly: %s", elapsed)
	}
}

func TestRunMissingExecutable(t *testing.T) {
	_, runError := clirunner.Runner{Executable: "definitely-not-installed-harness"}.Run(context.Background(), func(clirunner.Workspace) (clirunner.Invocation, error) {
		return clirunner.Invocation{}, nil
	})
	if runError == nil || !strings.Contains(runError.Error(), "not found") {
		t.Fatalf("expected not found, got %v", runError)
	}
}

func TestRunOutputLimit(t *testing.T) {
	harnesstest.Install(t, "chatty-cli", harnesstest.Output{Stdout: strings.Repeat("x", 4096)})
	_, runError := clirunner.Runner{Executable: "chatty-cli", MaximumOutputBytes: 1024}.Run(context.Background(), func(clirunner.Workspace) (clirunner.Invocation, error) {
		return clirunner.Invocation{}, nil
	})
	if runError == nil || !strings.Contains(runError.Error(), "more than 1024 bytes") {
		t.Fatalf("expected an output limit error, got %v", runError)
	}
}
