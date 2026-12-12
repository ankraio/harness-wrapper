// Package clibackend adapts a command-line coding harness to the backend interface. It
// renders the request with the shared tool-call protocol, runs the harness once in a
// fresh workspace, validates the reply, retries once when the reply breaks the protocol,
// and turns provider errors the harness prints as text into errors.
package clibackend

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/clirunner"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/toolprotocol"
	"github.com/ankraio/harness-wrapper/internal/upstreamerror"
)

// Run is what one harness invocation must do.
type Run struct {
	// Model is the harness model id; empty means the harness default.
	Model string
	// SystemPrompt is empty when the harness takes no system prompt flag; it was inlined.
	SystemPrompt string
	Prompt       string
	// Schema is the reply envelope schema, or nil for a plain-text answer.
	Schema json.RawMessage
}

// Harness is one CLI harness: how to invoke it and how to read its output.
type Harness interface {
	// Name is the backend name, for example "codex".
	Name() string
	// SeparateSystemPrompt reports whether the harness takes a system prompt flag.
	SeparateSystemPrompt() bool
	// Invocation builds the process invocation. It must disable every built-in tool.
	Invocation(workspace clirunner.Workspace, run Run) (clirunner.Invocation, error)
	// Parse reads a finished run. Failures the harness reported come back as *backend.Error.
	Parse(result clirunner.Result) (toolprotocol.Output, conversation.Usage, error)
	// Secrets lists credentials to redact from any text that leaves the backend.
	Secrets() []string
}

// Backend is a backend.Backend over one CLI harness.
type Backend struct {
	harness Harness
	runner  clirunner.Runner
	models  []string
}

// New builds a CLI backend. models are the backend-local ids it advertises.
func New(harness Harness, runner clirunner.Runner, models []string) *Backend {
	return &Backend{harness: harness, runner: runner, models: models}
}

// Name implements backend.Backend.
func (cli *Backend) Name() string { return cli.harness.Name() }

// Models implements backend.Backend.
func (cli *Backend) Models(context.Context) []string {
	return append([]string{backend.DefaultModelAlias}, cli.models...)
}

// Ready implements backend.Backend: the harness executable must be on PATH.
func (cli *Backend) Ready(context.Context) error {
	if _, lookupError := exec.LookPath(cli.runner.Executable); lookupError != nil {
		return errors.New("harness executable not found")
	}
	return nil
}

// Complete implements backend.Backend.
func (cli *Backend) Complete(ctx context.Context, request conversation.Request) (conversation.Completion, error) {
	var toolset *toolprotocol.Toolset
	if request.ToolsActive() {
		compiled, compileError := toolprotocol.CompileTools(request.Tools)
		if compileError != nil {
			return conversation.Completion{}, backend.NewError(backend.KindInvalidRequest, "%v", compileError)
		}
		toolset = compiled
	}
	rendered := toolprotocol.Render(request, toolset, toolprotocol.RenderOptions{SeparateSystemPrompt: cli.harness.SeparateSystemPrompt()})
	run := Run{Model: request.Model, SystemPrompt: rendered.SystemPrompt, Prompt: rendered.Prompt, Schema: rendered.Schema}

	output, usage, runError := cli.runOnce(ctx, run)
	if runError != nil {
		return conversation.Completion{}, runError
	}
	completion, parseError := toolprotocol.Parse(output, request, toolset)
	var protocolFailure *toolprotocol.ProtocolError
	if errors.As(parseError, &protocolFailure) {
		run.Prompt = toolprotocol.RetryPrompt(rendered, protocolFailure)
		retryOutput, retryUsage, retryError := cli.runOnce(ctx, run)
		if retryError != nil {
			return conversation.Completion{}, retryError
		}
		usage.InputTokens += retryUsage.InputTokens
		usage.OutputTokens += retryUsage.OutputTokens
		completion, parseError = toolprotocol.Parse(retryOutput, request, toolset)
		if errors.As(parseError, &protocolFailure) {
			return conversation.Completion{}, backend.NewError(backend.KindInvalidOutput,
				"%s did not return a valid reply after one retry: %s", cli.harness.Name(), upstreamerror.Redact(protocolFailure.Reason, cli.harness.Secrets()...))
		}
	}
	if parseError != nil {
		return conversation.Completion{}, backend.AsError(parseError)
	}
	completion.Usage = usage
	return completion, nil
}

func (cli *Backend) runOnce(ctx context.Context, run Run) (toolprotocol.Output, conversation.Usage, error) {
	result, runError := cli.runner.Run(ctx, func(workspace clirunner.Workspace) (clirunner.Invocation, error) {
		return cli.harness.Invocation(workspace, run)
	})
	if runError != nil {
		return toolprotocol.Output{}, conversation.Usage{}, runError
	}
	output, usage, parseError := cli.harness.Parse(result)
	if parseError != nil {
		classified := backend.AsError(parseError)
		classified.Message = upstreamerror.Redact(classified.Message, cli.harness.Secrets()...)
		return toolprotocol.Output{}, conversation.Usage{}, classified
	}
	if len(output.Structured) == 0 {
		if category := upstreamerror.Detect(output.Text); category != upstreamerror.CategoryNone {
			return toolprotocol.Output{}, conversation.Usage{}, ClassifiedError(cli.harness.Name(), output.Text, cli.harness.Secrets())
		}
	}
	return output, usage, nil
}

// ClassifiedError builds the error for a failure message a harness reported, choosing the
// kind from the message text and redacting credentials.
func ClassifiedError(harnessName, message string, secrets []string) *backend.Error {
	kind := backend.KindUpstream
	if upstreamerror.Classify(message) == upstreamerror.CategoryAuthentication {
		kind = backend.KindUpstreamAuthentication
	}
	redacted := upstreamerror.Redact(message, secrets...)
	if redacted == "" {
		redacted = "no error message"
	}
	return backend.NewError(kind, "%s reported an error: %s", harnessName, redacted)
}
