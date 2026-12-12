// Package grok runs xAI's official Grok Build CLI ("grok") in headless mode with every
// tool denied.
//
// Invocation: grok --output-format json --no-auto-update --no-alt-screen --verbatim
// --deny '*' --disallowed-tools ... --disable-web-search --no-subagents --no-plan
// --max-turns 4 --cwd DIR [-m M] --system-prompt-override S [--json-schema SCHEMA]
// --prompt-file FILE. A project settings file in the run directory also sets
// defaultMode "dontAsk" and denies every tool.
// See https://docs.grok.com/build/cli/headless-scripting and the headless guide in
// https://github.com/xai-org/grok-build (crates/codegen/xai-grok-pager/docs/user-guide/14-headless-mode.md).
package grok

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/clibackend"
	"github.com/ankraio/harness-wrapper/internal/clirunner"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/harness"
	"github.com/ankraio/harness-wrapper/internal/toolprotocol"
)

// Name is the backend name and model prefix.
const Name = "grok"

// DisallowedTools are removed from the toolset outright, in addition to the deny-all rule.
const DisallowedTools = "run_terminal_cmd,search_replace,web_search,web_fetch,Agent"

// projectSettings makes the run directory deny every tool and never prompt.
const projectSettings = `{"permissions":{"defaultMode":"dontAsk","deny":["*"]}}`

// Harness adapts Grok Build.
type Harness struct {
	// APIKey is passed as XAI_API_KEY.
	APIKey string
}

// Name implements clibackend.Harness.
func (Harness) Name() string { return Name }

// SeparateSystemPrompt implements clibackend.Harness.
func (Harness) SeparateSystemPrompt() bool { return true }

// Secrets implements clibackend.Harness.
func (grok Harness) Secrets() []string { return []string{grok.APIKey} }

// Invocation implements clibackend.Harness.
func (grok Harness) Invocation(workspace clirunner.Workspace, run clibackend.Run) (clirunner.Invocation, error) {
	settingsDirectory := filepath.Join(workspace.Directory, ".claude")
	if makeError := os.MkdirAll(settingsDirectory, 0o700); makeError != nil {
		return clirunner.Invocation{}, backend.NewError(backend.KindUpstream, "could not prepare the grok settings")
	}
	if writeError := os.WriteFile(filepath.Join(settingsDirectory, "settings.json"), []byte(projectSettings), 0o600); writeError != nil {
		return clirunner.Invocation{}, backend.NewError(backend.KindUpstream, "could not write the grok settings")
	}
	promptPath, writeError := workspace.WriteFile("prompt.txt", []byte(run.Prompt))
	if writeError != nil {
		return clirunner.Invocation{}, backend.NewError(backend.KindUpstream, "could not write the prompt")
	}
	arguments := []string{
		"--output-format", "json",
		"--no-auto-update",
		"--no-alt-screen",
		"--verbatim",
		"--deny", "*",
		"--disallowed-tools", DisallowedTools,
		"--disable-web-search",
		"--no-subagents",
		"--no-plan",
		"--max-turns", "4",
		"--cwd", workspace.Directory,
	}
	if run.Model != "" {
		arguments = append(arguments, "--model", run.Model)
	}
	if run.SystemPrompt != "" {
		arguments = append(arguments, "--system-prompt-override", run.SystemPrompt)
	}
	if run.Schema != nil {
		arguments = append(arguments, "--json-schema", string(run.Schema))
	}
	arguments = append(arguments, "--prompt-file", promptPath)
	return clirunner.Invocation{
		Arguments: arguments,
		Environment: map[string]string{
			"XAI_API_KEY": grok.APIKey,
			"GROK_HOME":   filepath.Join(workspace.Home, ".grok"),
			"GROK_MEMORY": "0",
		},
	}, nil
}

type result struct {
	Type             string          `json:"type"`
	Message          string          `json:"message"`
	Text             string          `json:"text"`
	StopReason       string          `json:"stopReason"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            struct {
		InputTokens          int `json:"input_tokens"`
		CacheReadInputTokens int `json:"cache_read_input_tokens"`
		OutputTokens         int `json:"output_tokens"`
	} `json:"usage"`
}

// Parse implements clibackend.Harness. grok --output-format json prints one object with
// the answer in "text", or {"type":"error","message":...} with a non-zero exit code.
func (grok Harness) Parse(output clirunner.Result) (toolprotocol.Output, conversation.Usage, error) {
	raw, found := harness.LastJSONObject(output.Stdout, func(json.RawMessage) bool { return true })
	if !found {
		return toolprotocol.Output{}, conversation.Usage{}, clibackend.ClassifiedError(Name,
			"no result (exit code "+strconv.Itoa(output.ExitCode)+"): "+harness.StderrSummary(output.Stderr), grok.Secrets())
	}
	var parsed result
	if decodeError := json.Unmarshal(raw, &parsed); decodeError != nil {
		return toolprotocol.Output{}, conversation.Usage{}, backend.NewError(backend.KindUpstream, "grok printed an unreadable result")
	}
	if parsed.Type == "error" {
		return toolprotocol.Output{}, conversation.Usage{}, clibackend.ClassifiedError(Name, parsed.Message, grok.Secrets())
	}
	if output.ExitCode != 0 {
		return toolprotocol.Output{}, conversation.Usage{}, clibackend.ClassifiedError(Name,
			"exit code "+strconv.Itoa(output.ExitCode)+": "+harness.StderrSummary(output.Stderr), grok.Secrets())
	}
	usage := conversation.Usage{
		InputTokens:  parsed.Usage.InputTokens + parsed.Usage.CacheReadInputTokens,
		OutputTokens: parsed.Usage.OutputTokens,
	}
	return toolprotocol.Output{Text: parsed.Text, Structured: parsed.StructuredOutput}, usage, nil
}
