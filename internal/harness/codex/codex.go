// Package codex runs OpenAI's Codex CLI ("codex exec") non-interactively with its shell,
// patch, browser, app, plugin, image and web-search tools turned off and the sandbox
// read-only.
//
// Invocation: codex exec --json --ephemeral --skip-git-repo-check --sandbox read-only
// --ignore-user-config --ignore-rules --disable <feature>... -c web_search="disabled"
// [-m M] [--output-schema FILE] -, with the prompt on stdin.
// See https://developers.openai.com/codex/noninteractive.
package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/clibackend"
	"github.com/ankraio/harness-wrapper/internal/clirunner"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/harness"
	"github.com/ankraio/harness-wrapper/internal/toolprotocol"
)

// Name is the backend name and model prefix.
const Name = "codex"

// DisabledFeatures are the Codex feature flags turned off for every run. They remove the
// tools that run commands, drive a browser or the desktop, call apps and plugins, or
// generate and view images, and stop Codex from starting a shell to snapshot its
// environment. Checked against codex-cli 0.177.3 ("codex features list").
var DisabledFeatures = []string{
	"shell_tool",
	"unified_exec",
	"apps",
	"plugins",
	"browser_use",
	"computer_use",
	"in_app_browser",
	"image_generation",
	"view_image",
	"shell_snapshot",
}

// Harness adapts Codex.
type Harness struct {
	// APIKey is passed as CODEX_API_KEY, the variable codex exec reads for API-key auth.
	APIKey string
}

// Name implements clibackend.Harness.
func (Harness) Name() string { return Name }

// SeparateSystemPrompt implements clibackend.Harness. codex exec has no system prompt
// flag, so the system prompt is placed at the top of the prompt.
func (Harness) SeparateSystemPrompt() bool { return false }

// Secrets implements clibackend.Harness.
func (codex Harness) Secrets() []string { return []string{codex.APIKey} }

// Invocation implements clibackend.Harness.
func (codex Harness) Invocation(workspace clirunner.Workspace, run clibackend.Run) (clirunner.Invocation, error) {
	codexHome := filepath.Join(workspace.Home, ".codex")
	if makeError := os.MkdirAll(codexHome, 0o700); makeError != nil {
		return clirunner.Invocation{}, backend.NewError(backend.KindUpstream, "could not prepare the codex home")
	}
	arguments := []string{
		"exec", "--json",
		"--ephemeral",
		"--skip-git-repo-check",
		"--sandbox", "read-only",
		"--ignore-user-config",
		"--ignore-rules",
		"--color", "never",
		"--cd", workspace.Directory,
	}
	for _, feature := range DisabledFeatures {
		arguments = append(arguments, "--disable", feature)
	}
	arguments = append(arguments, "-c", `web_search="disabled"`)
	if run.Model != "" {
		arguments = append(arguments, "--model", run.Model)
	}
	if run.Schema != nil {
		schemaPath, writeError := workspace.WriteFile("envelope-schema.json", run.Schema)
		if writeError != nil {
			return clirunner.Invocation{}, backend.NewError(backend.KindUpstream, "could not write the output schema")
		}
		arguments = append(arguments, "--output-schema", schemaPath)
	}
	arguments = append(arguments, "-")
	return clirunner.Invocation{
		Arguments: arguments,
		Stdin:     run.Prompt,
		Environment: map[string]string{
			"CODEX_API_KEY": codex.APIKey,
			"CODEX_HOME":    codexHome,
		},
	}, nil
}

type event struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Item    struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Parse implements clibackend.Harness. codex exec --json prints one JSON event per line:
// thread.started, turn.started, item.* (the answer is an item of type agent_message),
// turn.completed with usage, or turn.failed and error events.
func (codex Harness) Parse(output clirunner.Result) (toolprotocol.Output, conversation.Usage, error) {
	var answer, failure, lastError string
	var usage conversation.Usage
	completed := false
	for _, line := range strings.Split(string(output.Stdout), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var parsed event
		if json.Unmarshal([]byte(line), &parsed) != nil {
			continue
		}
		switch parsed.Type {
		case "item.completed":
			if parsed.Item.Type == "agent_message" {
				answer = parsed.Item.Text
			}
		case "turn.completed":
			completed = true
			usage.InputTokens += parsed.Usage.InputTokens
			usage.OutputTokens += parsed.Usage.OutputTokens
		case "turn.failed":
			failure = parsed.Error.Message
		case "error":
			lastError = parsed.Message
		}
	}
	if failure != "" {
		return toolprotocol.Output{}, conversation.Usage{}, clibackend.ClassifiedError(Name, failure, codex.Secrets())
	}
	if !completed || answer == "" {
		reason := lastError
		if reason == "" {
			reason = "no answer (exit code " + strconv.Itoa(output.ExitCode) + "): " + harness.StderrSummary(output.Stderr)
		}
		return toolprotocol.Output{}, conversation.Usage{}, clibackend.ClassifiedError(Name, reason, codex.Secrets())
	}
	return toolprotocol.Output{Text: answer}, usage, nil
}
