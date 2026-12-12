// Package claudecode runs Anthropic's Claude Code CLI ("claude") in print mode with every
// built-in tool removed.
//
// Invocation: claude -p --bare --output-format json --tools "" --no-session-persistence
// --strict-mcp-config --disable-slash-commands --permission-mode dontAsk
// [--model M] --system-prompt S [--json-schema SCHEMA], with the prompt on stdin.
// See https://code.claude.com/docs/en/headless and https://code.claude.com/docs/en/cli-reference.
package claudecode

import (
	"encoding/json"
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
const Name = "claude-code"

// Harness adapts Claude Code.
type Harness struct {
	// APIKey is passed as ANTHROPIC_API_KEY. Bare mode reads no other credential.
	APIKey string
}

// Name implements clibackend.Harness.
func (Harness) Name() string { return Name }

// SeparateSystemPrompt implements clibackend.Harness.
func (Harness) SeparateSystemPrompt() bool { return true }

// Secrets implements clibackend.Harness.
func (claude Harness) Secrets() []string { return []string{claude.APIKey} }

// Invocation implements clibackend.Harness.
func (claude Harness) Invocation(workspace clirunner.Workspace, run clibackend.Run) (clirunner.Invocation, error) {
	arguments := []string{
		"-p", "--bare",
		"--output-format", "json",
		"--tools", "",
		"--no-session-persistence",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--permission-mode", "dontAsk",
	}
	if run.Model != "" {
		arguments = append(arguments, "--model", run.Model)
	}
	if run.SystemPrompt != "" {
		arguments = append(arguments, "--system-prompt", run.SystemPrompt)
	}
	if run.Schema != nil {
		arguments = append(arguments, "--json-schema", string(run.Schema))
	}
	return clirunner.Invocation{
		Arguments: arguments,
		Stdin:     run.Prompt,
		Environment: map[string]string{
			"ANTHROPIC_API_KEY":                        claude.APIKey,
			"CLAUDE_CONFIG_DIR":                        filepath.Join(workspace.Home, ".claude"),
			"DISABLE_AUTOUPDATER":                      "1",
			"DISABLE_TELEMETRY":                        "1",
			"DISABLE_ERROR_REPORTING":                  "1",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		},
	}, nil
}

type result struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	APIErrorStatus   int             `json:"api_error_status"`
	Usage            struct {
		InputTokens              int `json:"input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		OutputTokens             int `json:"output_tokens"`
	} `json:"usage"`
}

// Parse implements clibackend.Harness. Claude Code prints one result object; a failed run
// still prints it, with is_error set and the provider's message as the result text.
func (claude Harness) Parse(output clirunner.Result) (toolprotocol.Output, conversation.Usage, error) {
	raw, found := harness.LastJSONObject(output.Stdout, func(line json.RawMessage) bool {
		var probe struct {
			Type string `json:"type"`
		}
		return json.Unmarshal(line, &probe) == nil && probe.Type == "result"
	})
	if !found {
		return toolprotocol.Output{}, conversation.Usage{}, clibackend.ClassifiedError(Name,
			"no result (exit code "+strconv.Itoa(output.ExitCode)+"): "+harness.StderrSummary(output.Stderr), claude.Secrets())
	}
	var parsed result
	if decodeError := json.Unmarshal(raw, &parsed); decodeError != nil {
		return toolprotocol.Output{}, conversation.Usage{}, backend.NewError(backend.KindUpstream, "claude-code printed an unreadable result")
	}
	if parsed.IsError || strings.HasPrefix(parsed.Subtype, "error") {
		failure := clibackend.ClassifiedError(Name, parsed.Result, claude.Secrets())
		if parsed.APIErrorStatus == 401 || parsed.APIErrorStatus == 403 {
			failure.Kind = backend.KindUpstreamAuthentication
		}
		return toolprotocol.Output{}, conversation.Usage{}, failure
	}
	usage := conversation.Usage{
		InputTokens:  parsed.Usage.InputTokens + parsed.Usage.CacheCreationInputTokens + parsed.Usage.CacheReadInputTokens,
		OutputTokens: parsed.Usage.OutputTokens,
	}
	return toolprotocol.Output{Text: parsed.Result, Structured: parsed.StructuredOutput}, usage, nil
}
