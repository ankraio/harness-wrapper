package claudecode_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/clibackend"
	"github.com/ankraio/harness-wrapper/internal/clirunner"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/harness/claudecode"
	"github.com/ankraio/harness-wrapper/internal/harness/harnesstest"
)

const fakeKey = "sk-ant-test-key-0123456789"

var weatherTool = conversation.ToolDefinition{
	Name:        "get_weather",
	Description: "Current weather for a city",
	Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}`),
}

func newBackend() *clibackend.Backend {
	return clibackend.New(claudecode.Harness{APIKey: fakeKey}, clirunner.Runner{Executable: "claude"}, []string{"sonnet"})
}

func TestPlainAnswerDisablesToolsAndPassesPromptOnStdin(t *testing.T) {
	fake := harnesstest.Install(t, "claude", harnesstest.Output{Fixture: "claude-code-text.json"})
	t.Setenv("HARNESS_WRAPPER_API_KEY", "server-secret-must-not-leak")

	completion, completeError := newBackend().Complete(context.Background(), conversation.Request{
		Model:    "sonnet",
		System:   "Be brief.",
		Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "What is the capital of France?"}},
	})
	if completeError != nil {
		t.Fatalf("Complete: %v", completeError)
	}
	if completion.Content != "Paris is the capital of France." || completion.FinishReason != conversation.FinishStop {
		t.Fatalf("unexpected completion: %+v", completion)
	}
	if completion.Usage.InputTokens != 15 || completion.Usage.OutputTokens != 9 {
		t.Fatalf("unexpected usage: %+v", completion.Usage)
	}
	arguments := fake.Arguments(1)
	for _, required := range []string{"-p", "--bare", "--no-session-persistence", "--strict-mcp-config", "--disable-slash-commands"} {
		if !harnesstest.Contains(arguments, required) {
			t.Errorf("missing %s in %q", required, arguments)
		}
	}
	if harnesstest.ArgumentFollowing(arguments, "--tools") != "" || !harnesstest.Contains(arguments, "--tools") {
		t.Errorf("built-in tools must be disabled with --tools \"\": %q", arguments)
	}
	if harnesstest.ArgumentFollowing(arguments, "--permission-mode") != "dontAsk" {
		t.Errorf("permission mode must be dontAsk: %q", arguments)
	}
	if harnesstest.ArgumentFollowing(arguments, "--model") != "sonnet" {
		t.Errorf("model not passed: %q", arguments)
	}
	if harnesstest.Contains(arguments, "--json-schema") {
		t.Errorf("a plain answer must not request a schema")
	}
	if fake.Stdin(1) != "What is the capital of France?" {
		t.Errorf("prompt not on stdin: %q", fake.Stdin(1))
	}
	environment := fake.Environment(1)
	if environment["ANTHROPIC_API_KEY"] != fakeKey {
		t.Errorf("ANTHROPIC_API_KEY not passed")
	}
	if _, leaked := environment["HARNESS_WRAPPER_API_KEY"]; leaked {
		t.Errorf("the server's own API key leaked into the harness environment")
	}
	if !strings.Contains(fake.WorkingDirectory(1), "harness-run-") {
		t.Errorf("harness did not run in a fresh run directory: %s", fake.WorkingDirectory(1))
	}
}

func TestToolCallFromStructuredOutput(t *testing.T) {
	fake := harnesstest.Install(t, "claude", harnesstest.Output{Fixture: "claude-code-tool-call.json"})

	completion, completeError := newBackend().Complete(context.Background(), conversation.Request{
		Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "Weather in Oslo?"}},
		Tools:    []conversation.ToolDefinition{weatherTool},
	})
	if completeError != nil {
		t.Fatalf("Complete: %v", completeError)
	}
	if completion.FinishReason != conversation.FinishToolCalls || len(completion.ToolCalls) != 1 {
		t.Fatalf("expected one tool call: %+v", completion)
	}
	call := completion.ToolCalls[0]
	if call.Name != "get_weather" || string(call.Arguments) != `{"city":"Oslo"}` || !strings.HasPrefix(call.Identifier, "call_") {
		t.Fatalf("unexpected call: %+v", call)
	}
	schema := harnesstest.ArgumentFollowing(fake.Arguments(1), "--json-schema")
	if !strings.Contains(schema, `"get_weather"`) {
		t.Errorf("schema must enumerate the tool names: %s", schema)
	}
	if harnesstest.Contains(fake.Arguments(1), "--model") {
		t.Errorf("the default model must not pass --model")
	}
}

func TestInvalidEnvelopeIsRetriedOnceThenFails(t *testing.T) {
	fake := harnesstest.Install(t, "claude",
		harnesstest.Output{Fixture: "claude-code-invalid-envelope.json"},
		harnesstest.Output{Fixture: "claude-code-invalid-envelope.json"},
	)
	_, completeError := newBackend().Complete(context.Background(), conversation.Request{
		Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "Weather in Oslo?"}},
		Tools:    []conversation.ToolDefinition{weatherTool},
	})
	var failure *backend.Error
	if !errors.As(completeError, &failure) || failure.Kind != backend.KindInvalidOutput {
		t.Fatalf("expected invalid output after the retry, got %v", completeError)
	}
	if fake.Runs() != 2 {
		t.Fatalf("expected exactly one retry, got %d runs", fake.Runs())
	}
	if !strings.Contains(fake.Stdin(2), "Your previous reply was rejected") {
		t.Errorf("the retry must explain the rejection: %q", fake.Stdin(2))
	}
}

func TestInvalidEnvelopeThenValidSucceeds(t *testing.T) {
	harnesstest.Install(t, "claude",
		harnesstest.Output{Fixture: "claude-code-invalid-envelope.json"},
		harnesstest.Output{Fixture: "claude-code-tool-call.json"},
	)
	completion, completeError := newBackend().Complete(context.Background(), conversation.Request{
		Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "Weather in Oslo?"}},
		Tools:    []conversation.ToolDefinition{weatherTool},
	})
	if completeError != nil || len(completion.ToolCalls) != 1 {
		t.Fatalf("expected the retry to succeed: %+v %v", completion, completeError)
	}
}

func TestAuthenticationErrorPrintedAsResultIsAnError(t *testing.T) {
	harnesstest.Install(t, "claude", harnesstest.Output{Fixture: "claude-code-authentication-error.json", ExitCode: 1})
	_, completeError := newBackend().Complete(context.Background(), conversation.Request{
		Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "hello"}},
	})
	var failure *backend.Error
	if !errors.As(completeError, &failure) || failure.Kind != backend.KindUpstreamAuthentication {
		t.Fatalf("expected an upstream authentication error, got %v", completeError)
	}
	if !strings.Contains(failure.Message, "Invalid API key") {
		t.Errorf("message should carry the provider's reason: %s", failure.Message)
	}
}

func TestErrorTextWithSuccessfulExitIsAnError(t *testing.T) {
	harnesstest.Install(t, "claude", harnesstest.Output{
		Stdout: `{"type":"result","subtype":"success","is_error":false,"result":"Invalid API key · Please run /login","usage":{}}`,
	})
	_, completeError := newBackend().Complete(context.Background(), conversation.Request{
		Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "hello"}},
	})
	var failure *backend.Error
	if !errors.As(completeError, &failure) || failure.Kind != backend.KindUpstreamAuthentication {
		t.Fatalf("error text returned as an answer must become an error, got %v", completeError)
	}
}

func TestMissingResultReportsStderr(t *testing.T) {
	harnesstest.Install(t, "claude", harnesstest.Output{Stderr: "Error: unknown option '--bogus'", ExitCode: 1})
	_, completeError := newBackend().Complete(context.Background(), conversation.Request{
		Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "hello"}},
	})
	if completeError == nil || !strings.Contains(completeError.Error(), "unknown option") {
		t.Fatalf("expected the stderr summary, got %v", completeError)
	}
}
