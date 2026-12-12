// Package antigravity runs Google's Antigravity CLI ("agy") in print mode against the
// Gemini API, with every tool action denied by permission rules.
//
// The Antigravity CLI cannot remove tools from the model's tool list. Each run therefore
// gets session-only settings that select the Gemini API provider, set toolPermission to
// "strict" (every tool action needs approval, which print mode cannot give, so it is
// denied), turn on the terminal sandbox, and deny the command, file, URL and MCP action
// namespaces outright.
//
// Invocation: agy --output-format json --settings JSON --disable-slash-commands
// [--model M] [--json-schema SCHEMA] --print=PROMPT.
// See https://antigravity.google/docs/cli/headless and https://antigravity.google/docs/cli/permissions.
package antigravity

import (
	"encoding/json"
	"strconv"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/clibackend"
	"github.com/ankraio/harness-wrapper/internal/clirunner"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/harness"
	"github.com/ankraio/harness-wrapper/internal/toolprotocol"
)

// Name is the backend name and model prefix.
const Name = "antigravity"

// MaximumPromptBytes bounds the prompt. agy takes the prompt as one command-line
// argument, and Linux limits a single argument to 128 KiB.
const MaximumPromptBytes = 120 << 10

// DeniedActions are the permission namespaces denied in every mode.
var DeniedActions = []string{
	"command(*)", "unsandboxed(*)",
	"read_file(*)", "write_file(*)",
	"read_url(*)", "execute_url(*)", "download_url(*)",
	"mcp(*)",
}

// Harness adapts the Antigravity CLI.
type Harness struct {
	// APIKey is passed as GEMINI_API_KEY; the session settings select the Gemini API provider.
	APIKey string
	// BaseURL, when set, is passed as GOOGLE_GEMINI_BASE_URL.
	BaseURL string
}

// Name implements clibackend.Harness.
func (Harness) Name() string { return Name }

// SeparateSystemPrompt implements clibackend.Harness. agy has no system prompt flag.
func (Harness) SeparateSystemPrompt() bool { return false }

// Secrets implements clibackend.Harness.
func (antigravity Harness) Secrets() []string { return []string{antigravity.APIKey} }

// SessionSettings is the settings object passed with --settings. It is never saved.
func SessionSettings() string {
	settings := map[string]any{
		"modelProvider":         "gemini",
		"toolPermission":        "strict",
		"enableTerminalSandbox": true,
		"disableSlashCommands":  true,
		"permissions":           map[string]any{"deny": DeniedActions},
	}
	encoded, _ := json.Marshal(settings)
	return string(encoded)
}

// Invocation implements clibackend.Harness.
func (antigravity Harness) Invocation(workspace clirunner.Workspace, run clibackend.Run) (clirunner.Invocation, error) {
	if len(run.Prompt) > MaximumPromptBytes {
		return clirunner.Invocation{}, backend.NewError(backend.KindInvalidRequest,
			"the conversation is too long for the antigravity backend (%d bytes; the limit is %d)", len(run.Prompt), MaximumPromptBytes)
	}
	arguments := []string{
		"--output-format", "json",
		"--settings", SessionSettings(),
		"--disable-slash-commands",
	}
	if run.Model != "" {
		arguments = append(arguments, "--model", run.Model)
	}
	if run.Schema != nil {
		arguments = append(arguments, "--json-schema", string(run.Schema))
	}
	arguments = append(arguments, "--print="+run.Prompt)
	environment := map[string]string{"GEMINI_API_KEY": antigravity.APIKey}
	if antigravity.BaseURL != "" {
		environment["GOOGLE_GEMINI_BASE_URL"] = antigravity.BaseURL
	}
	return clirunner.Invocation{Arguments: arguments, Environment: environment}, nil
}

type result struct {
	Status           string          `json:"status"`
	Response         string          `json:"response"`
	Error            string          `json:"error"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// Parse implements clibackend.Harness. agy --output-format json prints one object with a
// status (SUCCESS, ERROR, CANCELED, ...), the response text, an error on failure, and
// structured_output when --json-schema was given.
func (antigravity Harness) Parse(output clirunner.Result) (toolprotocol.Output, conversation.Usage, error) {
	raw, found := harness.LastJSONObject(output.Stdout, func(line json.RawMessage) bool {
		var probe struct {
			Status string `json:"status"`
		}
		return json.Unmarshal(line, &probe) == nil && probe.Status != ""
	})
	if !found {
		return toolprotocol.Output{}, conversation.Usage{}, clibackend.ClassifiedError(Name,
			"no result (exit code "+strconv.Itoa(output.ExitCode)+"): "+harness.StderrSummary(output.Stderr), antigravity.Secrets())
	}
	var parsed result
	if decodeError := json.Unmarshal(raw, &parsed); decodeError != nil {
		return toolprotocol.Output{}, conversation.Usage{}, backend.NewError(backend.KindUpstream, "antigravity printed an unreadable result")
	}
	if parsed.Status != "SUCCESS" {
		message := parsed.Error
		if message == "" {
			message = "the run ended with status " + parsed.Status
		}
		return toolprotocol.Output{}, conversation.Usage{}, clibackend.ClassifiedError(Name, message, antigravity.Secrets())
	}
	usage := conversation.Usage{InputTokens: parsed.Usage.InputTokens, OutputTokens: parsed.Usage.OutputTokens}
	return toolprotocol.Output{Text: parsed.Response, Structured: parsed.StructuredOutput}, usage, nil
}
