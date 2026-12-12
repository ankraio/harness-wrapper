package codex_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/clibackend"
	"github.com/ankraio/harness-wrapper/internal/clirunner"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/harness/codex"
	"github.com/ankraio/harness-wrapper/internal/harness/harnesstest"
)

const fakeKey = "sk-test-codex-0123456789"

func request() conversation.Request {
	return conversation.Request{
		Model:  "gpt-test",
		System: "Be brief.",
		Messages: []conversation.Message{
			{Role: conversation.RoleUser, Content: "Weather in Oslo?"},
		},
		Tools: []conversation.ToolDefinition{{
			Name:       "get_weather",
			Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
		}},
	}
}

func TestToolCallFromAgentMessage(t *testing.T) {
	fake := harnesstest.Install(t, "codex", harnesstest.Output{Fixture: "codex-text.jsonl"})
	backendUnderTest := clibackend.New(codex.Harness{APIKey: fakeKey}, clirunner.Runner{Executable: "codex"}, nil)

	completion, completeError := backendUnderTest.Complete(context.Background(), request())
	if completeError != nil {
		t.Fatalf("Complete: %v", completeError)
	}
	if len(completion.ToolCalls) != 1 || string(completion.ToolCalls[0].Arguments) != `{"city":"Oslo"}` {
		t.Fatalf("unexpected completion: %+v", completion)
	}
	if completion.Usage.InputTokens != 1000 || completion.Usage.OutputTokens != 50 {
		t.Errorf("unexpected usage: %+v", completion.Usage)
	}
	arguments := fake.Arguments(1)
	if arguments[0] != "exec" || !harnesstest.Contains(arguments, "--json") || arguments[len(arguments)-1] != "-" {
		t.Errorf("unexpected invocation: %q", arguments)
	}
	if harnesstest.ArgumentFollowing(arguments, "--sandbox") != "read-only" {
		t.Errorf("sandbox must be read-only: %q", arguments)
	}
	for _, feature := range codex.DisabledFeatures {
		found := false
		for index, argument := range arguments {
			if argument == "--disable" && index+1 < len(arguments) && arguments[index+1] == feature {
				found = true
			}
		}
		if !found {
			t.Errorf("feature %s is not disabled", feature)
		}
	}
	if !harnesstest.Contains(arguments, `web_search="disabled"`) {
		t.Errorf("web search must be disabled")
	}
	if !harnesstest.Contains(arguments, "--ephemeral") || !harnesstest.Contains(arguments, "--ignore-user-config") {
		t.Errorf("runs must not persist sessions or read user config")
	}
	schemaPath := harnesstest.ArgumentFollowing(arguments, "--output-schema")
	if schemaPath == "" {
		t.Fatalf("tools need --output-schema")
	}
	if _, statError := os.Stat(schemaPath); !os.IsNotExist(statError) {
		t.Errorf("the run directory must be removed after the run, but %s still exists", schemaPath)
	}
	stdin := fake.Stdin(1)
	if !strings.Contains(stdin, "Be brief.") || !strings.Contains(stdin, "get_weather") {
		t.Errorf("codex has no system prompt flag, so the system prompt and tools must be in the prompt")
	}
	environment := fake.Environment(1)
	if environment["CODEX_API_KEY"] != fakeKey || environment["CODEX_HOME"] == "" {
		t.Errorf("CODEX_API_KEY and CODEX_HOME must be set")
	}
}

func TestTurnFailedIsAnAuthenticationError(t *testing.T) {
	harnesstest.Install(t, "codex", harnesstest.Output{Fixture: "codex-authentication-error.jsonl", ExitCode: 1})
	backendUnderTest := clibackend.New(codex.Harness{APIKey: fakeKey}, clirunner.Runner{Executable: "codex"}, nil)
	_, completeError := backendUnderTest.Complete(context.Background(), request())
	var failure *backend.Error
	if !errors.As(completeError, &failure) || failure.Kind != backend.KindUpstreamAuthentication {
		t.Fatalf("expected an authentication error, got %v", completeError)
	}
	if strings.Contains(failure.Message, "sk-fake") {
		t.Errorf("credential fragments must be redacted: %s", failure.Message)
	}
}
